package redis

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dobyte/due/v2/core/tls"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/utils/xuuid"
	"github.com/redis/go-redis/v9"
)

const minIDClockBuffer = time.Second

// Eventbus delivers events through Redis.
type Eventbus struct {
	err         error
	opts        *options
	builtin     bool
	life        *driver.Lifetime
	lastWarning atomic.Int64
	sweeps      sync.Map // stream -> exclusive upper bound for the next expiry page
	mu          sync.Mutex
	consumers   map[topicKey]*consumer
}

type topicKey struct {
	topic   string
	balance bool
}

// NewEventbus creates a Redis event bus.
func NewEventbus(opts ...Option) *Eventbus {
	var (
		b *Eventbus
		o = defaultOptions()
	)
	for _, opt := range opts {
		opt(o)
	}
	b = &Eventbus{
		opts:      o,
		builtin:   o.client == nil,
		life:      driver.NewLifetime(o.ctx),
		consumers: make(map[topicKey]*consumer),
	}
	if b.builtin {
		cfg := &redis.UniversalOptions{
			Addrs:      o.addrs,
			DB:         o.db,
			Username:   o.username,
			Password:   o.password,
			MaxRetries: o.maxRetries,
		}
		if o.certFile != "" && o.keyFile != "" && o.caFile != "" {
			cfg.TLSConfig, b.err = tls.MakeRedisTLSConfig(o.certFile, o.keyFile, o.caFile)
			if b.err != nil {
				return b
			}
		}
		o.client = redis.NewUniversalClient(cfg)
	}
	return b
}

// BroadcastError means the stream write succeeded, but delivery to Pub/Sub failed.
// Retrying the entire publish can duplicate the durable event.
type BroadcastError struct {
	ID     string
	Reason string
}

func (e *BroadcastError) Error() string {
	return fmt.Sprintf("event %s stored in stream, broadcast failed: %s", e.ID, e.Reason)
}

// Keep stream writes and broadcasts ordered. A channel is not a Redis key.
// Check trimming first so an unsupported operation fails before appending.
var publishScript = redis.NewScript(`
 local cutoff, cursor, status = ARGV[1], ARGV[5], ''
 -- Compare unsigned decimal components without losing precision in Lua doubles.
 local function less(a,b)
   local am,as = string.match(a,'^(%d+)%-(%d+)$')
   local bm,bs = string.match(b,'^(%d+)%-(%d+)$')
   if am == bm then am,bm = as,bs end
   if #am ~= #bm then return #am < #bm end
   return am < bm
 end
 local pending = redis.pcall('XPENDING', KEYS[1], ARGV[4], '-', '+', 1)
 if pending and pending.err and not string.match(pending.err, '^NOGROUP') then
   return pending
 end
 -- With no explicit expiry, never advance MINID past the group's read position.
 -- The last delivered entry itself may be retained until the next delivery.
 if ARGV[6] == '1' and pending and not pending.err then
   for _,group in ipairs(redis.call('XINFO','GROUPS',KEYS[1])) do
     local name,last
     for i=1,#group,2 do
       if group[i]=='name' then name=group[i+1] end
       if group[i]=='last-delivered-id' then last=group[i+1] end
     end
     if name==ARGV[4] then
       if last=='0' then last='0-0' end
       if less(last,cutoff) then cutoff=last end
     end
   end
 end
 local nextCursor = ''
 if pending and pending[1] then
   local oldest = pending[1][1]
   if pending[1][3] >= 60000 then status = 'backlog' end
   if less(oldest,cutoff) then
     local upper = cutoff
     if cursor~='' and less(oldest,cursor) and less(cursor,cutoff) then upper=cursor end
     local expired = redis.call('XREVRANGE', KEYS[1], '(' .. upper, oldest, 'COUNT', 16)
     if #expired > 0 then
       local owners = redis.call('XPENDING', KEYS[1], ARGV[4], expired[#expired][1], expired[1][1], 17)
       local pendingIDs, remove = {}, {}
       for _, item in ipairs(owners) do pendingIDs[item[1]] = true end
       for _, entry in ipairs(expired) do
         local id = entry[1]
         if not pendingIDs[id] then
           -- Deleted entries may still have PEL records. A truncated range
           -- cannot prove that an unseen ID has already been acknowledged.
           if #owners < 17 or #redis.call('XPENDING', KEYS[1], ARGV[4], id, id, 1) == 0 then
             remove[#remove+1] = id
           end
         end
       end
       if #remove > 0 then redis.call('XDEL', KEYS[1], unpack(remove)) end
     end
     if #expired == 16 then nextCursor=expired[16][1] end
     cutoff = oldest
   end
 end
 redis.call('XTRIM', KEYS[1], 'MINID', cutoff)
 redis.call('XADD', KEYS[1], '*', 'payload', ARGV[2])
 local result = redis.pcall('PUBLISH', ARGV[3], ARGV[2])
 if not result then return {'PUBLISH failed', nextCursor} end
 if type(result) == 'table' and result.err then return {result.err, nextCursor} end
 return {status,nextCursor}
`)

// Publish creates a new ID for each publish attempt.
func (b *Eventbus) Publish(ctx context.Context, topic string, payload any) error {
	return b.PublishWithID(ctx, topic, xuuid.UUID(), payload)
}

// PublishWithID preserves the supplied ID without deduplicating messages.
func (b *Eventbus) PublishWithID(ctx context.Context, topic, id string, payload any) error {
	if b.err != nil {
		return b.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := driver.Encode(topic, id, payload, time.Now())
	if err != nil {
		return err
	}
	if err = b.life.Begin(ctx); err != nil {
		return err
	}
	defer b.life.End()
	var (
		cursor string
		cutoff = time.Now().Add(-max(0, b.opts.staleDuration)).Add(-minIDClockBuffer)
		stream = b.doMakeStream(topic)
	)
	if saved, ok := b.sweeps.Load(stream); ok {
		cursor = saved.(string)
	}
	result, err := publishScript.Run(ctx, b.opts.client, []string{stream},
		strconv.FormatInt(cutoff.UnixMilli(), 10)+"-0", raw, b.doMakeChannel(topic), b.doMakeGroupID(topic), cursor, b.opts.staleDuration <= 0).StringSlice()
	if err != nil {
		return err
	}
	if len(result) != 2 {
		return errors.ErrInvalidMessage
	}
	if result[1] != "" {
		b.sweeps.Store(stream, result[1])
	} else if cursor != "" {
		b.sweeps.CompareAndDelete(stream, cursor)
	}
	if reason := result[0]; reason != "" && reason != "backlog" {
		return &BroadcastError{ID: id, Reason: reason}
	}
	if result[0] == "backlog" {
		var (
			last = b.lastWarning.Load()
			now  = time.Now().Unix()
		)
		if now-last >= 60 && b.lastWarning.CompareAndSwap(last, now) {
			log.Warnf("Redis stream %s has pending deliveries idle for at least one minute", b.doMakeStream(topic))
		}
		return nil
	}
	return nil
}

// Subscribe registers a broadcast or balanced handler and waits for readiness.
func (b *Eventbus) Subscribe(ctx context.Context, topic string, h eventbus.EventHandler, balance ...bool) (eventbus.Subscription, error) {
	if h == nil {
		return nil, errors.ErrInvalidArgument
	}
	return b.subscribe(ctx, topic, driver.Adapt(h), driver.LegacyMode(balance))
}

// SubscribeReliable consumes retained messages in a group and retries failed deliveries.
func (b *Eventbus) SubscribeReliable(ctx context.Context, topic string, h eventbus.ReliableEventHandler) (eventbus.Subscription, error) {
	return b.subscribe(ctx, topic, h, driver.Reliable)
}

func (b *Eventbus) subscribe(ctx context.Context, topic string, h eventbus.ReliableEventHandler, mode driver.Mode) (eventbus.Subscription, error) {
	if b.err != nil {
		return nil, b.err
	}
	if h == nil || topic == "" || !utf8.ValidString(topic) {
		return nil, errors.ErrInvalidArgument
	}
	if err := b.life.Begin(ctx); err != nil {
		return nil, err
	}
	defer b.life.End()
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var (
		c   *consumer
		sub *subscription
		key = topicKey{topic: topic, balance: mode != driver.Broadcast}
	)
	b.mu.Lock()
	c = b.consumers[key]
	if c == nil {
		c = newConsumer(b, key)
		c.mode = mode
		b.consumers[key] = c
		b.life.Go(c.run)
	} else if c.mode != mode {
		b.mu.Unlock()
		return nil, errors.ErrInvalidArgument
	}
	sub = newSubscription(c, h)
	err := c.subscribeLocked(wait, sub)
	b.mu.Unlock()
	if err != nil {
		_ = sub.Unsubscribe(ctx)
		return nil, err
	}
	return sub, nil
}

// Close stops subscriptions and releases resources owned by the bus.
func (b *Eventbus) Close() error {
	return b.life.Close(func() error {
		b.mu.Lock()
		clear(b.consumers)
		b.mu.Unlock()
		if b.err != nil {
			return b.err
		}
		if b.builtin {
			return b.opts.client.Close()
		}
		return nil
	})
}

func (b *Eventbus) doMakeChannel(topic string) string {
	if b.opts.prefix == "" {
		return topic
	}
	return b.opts.prefix + ":" + topic
}

func (b *Eventbus) key(kind, topic string) string {
	prefix := b.opts.streamPrefix
	if prefix == "" {
		prefix = b.opts.prefix
	}
	if prefix == "" {
		prefix = defaultPrefix
	}
	return prefix + ":" + kind + ":" + topic
}

func (b *Eventbus) doMakeStream(topic string) string  { return b.key("stream", topic) }
func (b *Eventbus) doMakeGroupID(topic string) string { return b.key("queue", topic) }
