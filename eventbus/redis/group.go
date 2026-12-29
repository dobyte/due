package redis

import (
	"context"
	"strings"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/utils/xuuid"
	"github.com/redis/go-redis/v9"
)

const (
	claimIdle          = 5 * time.Second
	emptyClaimInterval = 250 * time.Millisecond
	maxClaimBurst      = 8
)

// Return codes for ownerScript's renew operation.
const (
	ownerLost = iota
	ownerFresh
	ownerTerminal
	ownerRedelivered
)

type groupReader struct {
	*consumer
	stream     string
	group      string
	name       string
	cursor     string
	initialID  string // only for a newly created group before successful startup
	claimRetry time.Time
	claimDelay time.Duration
	claimBurst int
	worker     driver.DeliveryWorker
	renewal    *time.Ticker // Used only by the serial delivery loop.
}

func (c *consumer) watchGroup() {
	var (
		delay = 100 * time.Millisecond
		start = "$"
		r     = &groupReader{
			consumer: c,
			stream:   c.eb.doMakeStream(c.key.topic),
			group:    c.eb.doMakeGroupID(c.key.topic),
			name:     xuuid.UUID(),
			cursor:   "0-0",
		}
	)
	defer r.worker.Close()
	if c.mode == driver.Reliable {
		start = "0"
	}
	if err := r.create(start); err != nil {
		c.failInitial(err)
		return
	}
	if err := r.start(); err != nil {
		r.release(r.initialID)
		c.failInitial(err)
		return
	}
	defer r.release("")
	for c.ctx.Err() == nil {
		err := r.read()
		if c.ctx.Err() != nil {
			return
		}
		if err == nil || errors.Is(err, redis.Nil) {
			delay = 100 * time.Millisecond
			continue
		}
		r.markUnavailable()
		if strings.HasPrefix(err.Error(), "NOGROUP") {
			// This group previously existed. Start from retained history so
			// events published between group loss and recovery aren't skipped.
			if err = r.create("0"); err == nil {
				r.cursor = "0-0"
				r.claimRetry = time.Time{}
				r.claimBurst = 0
				r.claimDelay = 0
				continue
			}
		}
		log.Warnf("read Redis group %s failed, retrying in %v: %v", r.group, delay, err)
		if !driver.Wait(c.ctx, delay) {
			return
		}
		delay = min(10*time.Second, 2*delay)
	}
}

// Register before another reader can decide that a failed startup was the
// only user of this group. An empty result means the group was already there.
var registerScript = redis.NewScript(`
 local key,group,name = KEYS[1],ARGV[1],ARGV[2]
 local result = redis.pcall('XGROUP','CREATE',key,group,ARGV[3],'MKSTREAM')
 if result and result.err and not string.match(result.err,'^BUSYGROUP') then return result end
 local created = result and not result.err
 local registered = redis.pcall('XGROUP','CREATECONSUMER',key,group,name)
 if not registered or (type(registered)=='table' and registered.err) then
   if created then redis.call('XGROUP','DESTROY',key,group) end
   return registered or redis.error_reply('consumer registration failed')
 end
 if not created then return '' end
 local groups = redis.pcall('XINFO','GROUPS',key)
 if groups and not groups.err then
   for _,g in ipairs(groups) do
     local fields = {}
     for i=1,#g,2 do fields[g[i]]=g[i+1] end
     if fields.name==group and fields['last-delivered-id'] then return fields['last-delivered-id'] end
   end
 end
 redis.call('XGROUP','DESTROY',key,group)
 return redis.error_reply('cannot verify new group position')
`)

func (r *groupReader) create(start string) error {
	id, err := registerScript.Run(r.ctx, r.eb.opts.client, []string{r.stream}, r.group, r.name, start).Text()
	r.initialID = id
	return err
}

// DELCONSUMER also deletes pending entries. Check and delete atomically.
// Roll back only our unchanged, exclusively owned, uncommitted new group.
var releaseScript = redis.NewScript(`
 local key,group,name = KEYS[1],ARGV[1],ARGV[2]
 local pending = redis.call('XPENDING',key,group,'-','+',1,name)
 if pending and #pending>0 then return 0 end
 if ARGV[3]~='' then
   local readers=redis.call('XINFO','CONSUMERS',key,group)
   if #readers==1 and readers[1][1]=='name' and readers[1][2]==name then
     for _,g in ipairs(redis.call('XINFO','GROUPS',key)) do
       local fields={}
       for i=1,#g,2 do fields[g[i]]=g[i+1] end
       if fields.name==group and fields.pending==0 and fields['last-delivered-id']==ARGV[3] then
         return redis.call('XGROUP','DESTROY',key,group)
       end
     end
   end
 end
 return redis.call('XGROUP','DELCONSUMER',key,group,name)
`)

func (r *groupReader) release(initialID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), time.Second)
	defer cancel()
	err := releaseScript.Run(ctx, r.eb.opts.client, []string{r.stream}, r.group, r.name, initialID).Err()
	if err != nil && !strings.HasPrefix(err.Error(), "NOGROUP") {
		log.Warnf("release Redis consumer %s/%s: %v", r.group, r.name, err)
	}
}

// Probe both commands before advertising readiness. A nonblocking group
// read may already return work; deliver it only after the probes succeed.
func (r *groupReader) start() error {
	// 0-0 cannot be a stream entry. Exercise exactly the script permissions
	// used by the owner checks without claiming or acknowledging real work.
	if err := ownerScript.Run(r.ctx, r.eb.opts.client, []string{r.stream}, r.group, r.name, "0-0", "probe").Err(); err != nil {
		return err
	}
	pending, err := r.claim()
	if err != nil {
		return err
	}
	fresh, err := r.fresh(-1)
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	if r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	r.signalReady()
	r.processBatch(pending, fresh)
	return nil
}

func (r *groupReader) claim() ([]redis.XMessage, error) {
	messages, next, err := r.eb.opts.client.XAutoClaim(r.ctx, &redis.XAutoClaimArgs{
		Stream: r.stream, Group: r.group, Consumer: r.name, Start: r.cursor, MinIdle: claimIdle, Count: 10,
	}).Result()
	if err != nil && !errors.Is(err, redis.Nil) {
		return nil, err
	}
	if next == "" {
		next = "0-0"
	}
	r.cursor = next
	// A page can be empty even when there are more pending entries to scan.
	// Throttle only after reaching the end with no work.
	if next == "0-0" && len(messages) == 0 {
		r.claimRetry = time.Now().Add(emptyClaimInterval)
	}
	return messages, nil
}

func (r *groupReader) fresh(block time.Duration) ([]redis.XStream, error) {
	return r.eb.opts.client.XReadGroup(r.ctx, &redis.XReadGroupArgs{
		Group: r.group, Consumer: r.name, Streams: []string{r.stream, ">"}, Block: block, Count: 1,
	}).Result()
}

func (r *groupReader) processBatch(pending []redis.XMessage, fresh []redis.XStream) {
	for _, msg := range pending {
		r.process(msg)
	}
	for _, stream := range fresh {
		for _, msg := range stream.Messages {
			r.process(msg)
		}
	}
}

// A transient reclaim error must not starve new deliveries.
func (r *groupReader) read() error {
	block := 500 * time.Millisecond
	if !time.Now().Before(r.claimRetry) {
		pending, err := r.claim()
		if err != nil {
			if strings.HasPrefix(err.Error(), "NOGROUP") {
				return err
			}
			r.claimDelay = min(10*time.Second, max(100*time.Millisecond, 2*r.claimDelay))
			r.claimRetry = time.Now().Add(r.claimDelay)
			log.Warnf("reclaim Redis group %s failed, retrying in %v: %v", r.group, r.claimDelay, err)
		} else {
			r.claimDelay = 0
			r.processBatch(pending, nil)
			// Poll for fresh work between pages, including empty pages with
			// a continuation cursor. Bound bursts on long or sparse lists.
			if r.cursor != "0-0" {
				r.claimBurst++
				block = -1
				if r.claimBurst >= maxClaimBurst {
					block = 50 * time.Millisecond
				}
			}
		}
	}
	if r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	if block >= 0 {
		r.claimBurst = 0
	}
	fresh, err := r.fresh(block)
	if err != nil && !errors.Is(err, redis.Nil) {
		return err
	}
	r.signalReady()
	r.processBatch(nil, fresh)
	return err
}

// An old owner may resume after the lease expired and another worker
// reclaimed the entry. Compare ownership and renew or acknowledge atomically.
var ownerScript = redis.NewScript(`
 local pending=redis.call('XPENDING', KEYS[1], ARGV[1], ARGV[3], ARGV[3], 1)
 if ARGV[4] == 'probe' then
   redis.call('XCLAIM', KEYS[1], ARGV[1], ARGV[2], 0, '0-0', 'JUSTID')
   return redis.call('XACK', KEYS[1], ARGV[1], '0-0')
 end
 if not pending or #pending == 0 or pending[1][2] ~= ARGV[2] then return 0 end
 if ARGV[4] == 'ack' then
   return redis.call('XACK', KEYS[1], ARGV[1], ARGV[3])
 end
 -- Reserve the high range of the PEL delivery counter for terminal failures.
 -- XAUTOCLAIM increments it and JUSTID preserves it across ownership changes.
 local terminal = 1073741824
 if ARGV[4] == 'dead' then
   return #redis.call('XCLAIM', KEYS[1], ARGV[1], ARGV[2], 0, ARGV[3], 'RETRYCOUNT', terminal, 'JUSTID')
 end
 local renewed = redis.call('XCLAIM', KEYS[1], ARGV[1], ARGV[2], 0, ARGV[3], 'JUSTID')
 if #renewed == 0 then return 0 end
 if pending[1][4] >= terminal then return 2 end
 if pending[1][4] > 1 then return 3 end
 return 1
`)

func (r *groupReader) owned(ctx context.Context, id, op string) bool {
	return r.ownerState(ctx, id, op) != ownerLost
}

// Ownership loss is definitive. A script failure is inconclusive: do not
// take more messages or abandon a terminal transition while Redis is unavailable.
func (r *groupReader) ownerState(ctx context.Context, id, op string) int {
	for delay := 100 * time.Millisecond; ctx.Err() == nil; delay = min(10*time.Second, delay*2) {
		n, err := r.tryOwner(ctx, id, op)
		if err == nil {
			return n
		}
		r.markUnavailable()
		if strings.HasPrefix(err.Error(), "NOGROUP") || !driver.Wait(ctx, delay) {
			return 0
		}
	}
	return 0
}

func (r *groupReader) tryOwner(ctx context.Context, id, op string) (int, error) {
	n, err := ownerScript.Run(ctx, r.eb.opts.client, []string{r.stream}, r.group, r.name, id, op).Int()
	if err != nil && ctx.Err() == nil {
		log.Warnf("Redis group %s %s %s failed: %v", r.group, op, id, err)
	}
	return n, err
}

func (r *groupReader) process(msg redis.XMessage) {
	if r.ctx.Err() != nil {
		return
	}
	// Check even fresh reads: the process may have paused since XREADGROUP.
	state := r.ownerState(r.ctx, msg.ID, "renew")
	raw, _ := msg.Values["payload"].(string)
	switch state {
	case ownerFresh, ownerRedelivered:
		// Decode only entries still eligible for business delivery.
	case ownerTerminal:
		r.deadLetter(msg, raw)
		return
	default:
		return
	}
	event, err := driver.DecodeString(raw)
	if err == nil && event.Topic != r.key.topic {
		err = errors.ErrInvalidMessage
	}
	if err == nil && r.eb.opts.staleDuration > 0 && time.Since(event.Timestamp) > r.eb.opts.staleDuration {
		// A redelivery may have failed just before persisting the dead letter marker.
		if state == ownerFresh {
			r.owned(r.ctx, msg.ID, "ack")
			return
		}
		err = errors.ErrDeadlineExceeded
	}
	if err == nil {
		r.eb.mu.Lock()
		if len(r.subs) == 0 {
			r.eb.mu.Unlock()
			return
		}
		var (
			owned bool
			sub   = r.subs[r.index%uint64(len(r.subs))]
		)
		r.index++
		r.eb.mu.Unlock()

		owned, err = r.deliver(msg.ID, sub, event)
		if !owned {
			return
		}
	}
	if r.ctx.Err() != nil {
		return
	}
	if err != nil {
		log.Errorf("Redis event %s/%s failed: %v", r.stream, msg.ID, err)
		if r.owned(r.ctx, msg.ID, "dead") {
			r.deadLetter(msg, raw)
		}
		return
	}
	r.owned(r.ctx, msg.ID, "ack")
}

func (r *groupReader) deadLetter(msg redis.XMessage, raw string) {
	// Preserve even malformed or binary fields without collisions with DLQ metadata.
	var (
		id     = msg.ID
		values = map[string]any{"source": id, "payload": raw}
	)
	for key, v := range msg.Values {
		if key != "payload" {
			values["field:"+key] = v
		}
	}
	if err := r.eb.opts.client.XAdd(r.ctx, &redis.XAddArgs{
		Stream: r.eb.key("dead", r.key.topic),
		Values: values,
	}).Err(); err != nil {
		log.Errorf("write Redis dead letter %s/%s: %v", r.stream, id, err)
		return
	}
	r.owned(r.ctx, id, "ack")
}

// deliver returns false if ownership could no longer be confirmed.
func (r *groupReader) deliver(id string, sub *subscription, event *eventbus.Event) (bool, error) {
	ctx, cancel := context.WithCancel(sub.ctx)
	defer cancel()
	if r.renewal == nil {
		r.renewal = time.NewTicker(claimIdle / 3)
	} else {
		r.renewal.Reset(claimIdle / 3)
	}
	defer r.renewal.Stop()
	return r.worker.DeliverWithRenewal(ctx, sub.handler, event, 3, r.renewal.C, func() bool {
		n, err := r.tryOwner(ctx, id, "renew")
		if err != nil {
			// Stop the callback promptly before waiting for the store to recover.
			cancel()
			r.ownerState(r.ctx, id, "renew")
			return false
		}
		return n != ownerLost
	})
}
