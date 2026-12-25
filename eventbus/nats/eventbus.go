package nats

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/dobyte/due/v2/utils/xuuid"
	"github.com/nats-io/nats.go"
)

// Eventbus delivers events through NATS.
type Eventbus struct {
	opts      *options
	life      *driver.Lifetime
	current   atomic.Pointer[nats.Conn]
	replay    atomic.Pointer[replayState]
	restored  atomic.Pointer[nats.Conn] // all active subscriptions are on this connection
	dial      chan struct{}
	setup     chan struct{}
	mu        sync.Mutex
	active    map[string]map[*subscription]*nats.Conn // exact subjects
	wildcards map[string]map[*subscription]*nats.Conn // fixed prefix through the last dot before a wildcard
	bindings  map[*nats.Conn]int                      // nil counts subscriptions awaiting a new handshake
	changed   chan struct{}
	// Only the dial owner changes the cooldown and the last error.
	retry   time.Time
	dialErr error
}

// NewEventbus creates a NATS event bus.
func NewEventbus(opts ...Option) *Eventbus {
	var (
		b *Eventbus
		o = defaultOptions()
	)
	for _, opt := range opts {
		opt(o)
	}
	b = &Eventbus{
		opts: o, life: driver.NewLifetime(context.Background()),
		dial: make(chan struct{}, 1), setup: make(chan struct{}, 1),
		active:   make(map[string]map[*subscription]*nats.Conn),
		bindings: make(map[*nats.Conn]int), changed: make(chan struct{}),
	}
	if o.conn != nil {
		b.watchReconnects(o.conn)
	} else {
		_, _ = b.connection(b.life.Context())
	}
	return b
}

// Let nats.go handle RECONNECTING. Only a terminally CLOSED owned
// connection needs replacement. Borrowed connections are never replaced.
func (b *Eventbus) connection(ctx context.Context) (*nats.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.opts.conn != nil {
		if b.opts.conn.IsClosed() {
			return nil, nats.ErrConnectionClosed
		}
		return b.opts.conn, nil
	}
	if conn := b.current.Load(); conn != nil && !conn.IsClosed() {
		return conn, nil
	}
	select {
	case b.dial <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.life.Context().Done():
		return nil, errors.ErrIllegalOperation
	}
	defer func() { <-b.dial }()
	if conn := b.current.Load(); conn != nil && !conn.IsClosed() {
		return conn, nil
	}
	if b.dialErr != nil && time.Now().Before(b.retry) {
		return nil, b.dialErr
	}
	conn, err := nats.Connect(b.opts.url, nats.Timeout(b.opts.timeout), nats.MaxReconnects(-1), nats.PermissionErrOnSubscribe(true))
	b.dialErr = err
	if err != nil {
		b.retry = time.Now().Add(time.Second)
		return nil, err
	}
	b.watchReconnects(conn)
	b.current.Store(conn)
	return conn, nil
}

// Record the binding only after the server has processed SUB. Keep the old
// binding during recovery so a publisher cannot race ahead on a new socket.
func (b *Eventbus) setBinding(s *subscription, conn *nats.Conn, remove bool) {
	b.mu.Lock()
	var (
		subs  map[*subscription]*nats.Conn
		key   = s.channel
		index = b.active
	)
	if i := strings.IndexAny(key, "*>"); i >= 0 {
		// Include only complete literal tokens. A leading wildcard has
		// an empty prefix and is considered for every published subject.
		key = key[:strings.LastIndexByte(key[:i], '.')+1]
		if b.wildcards == nil {
			b.wildcards = make(map[string]map[*subscription]*nats.Conn)
		}
		index = b.wildcards
	}
	subs = index[key]
	if previous, ok := subs[s]; ok {
		b.bindings[previous]--
		if b.bindings[previous] == 0 {
			delete(b.bindings, previous)
		}
	}
	if remove {
		delete(subs, s)
		if len(subs) == 0 {
			delete(index, key)
		}
	} else {
		if subs == nil {
			subs = make(map[*subscription]*nats.Conn)
			index[key] = subs
		}
		subs[s] = conn
		b.bindings[conn]++
		if conn == nil || b.restored.Load() != conn {
			b.restored.Store(nil)
		}
	}
	b.notifyLocked()
	b.mu.Unlock()
}

func (b *Eventbus) notifyLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *Eventbus) restoring(conn *nats.Conn, channel string) (<-chan struct{}, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	verified, err := b.replayStatus(conn)
	if verified && (len(b.bindings) == 0 || (len(b.bindings) == 1 && b.bindings[conn] > 0)) {
		b.restored.Store(conn)
		return nil, nil
	}
	changed := b.changed
	if err != nil {
		changed = nil
	}
	for sub, bound := range b.active[channel] {
		if (!verified || bound != conn) && sub.ctx.Err() == nil {
			return changed, err
		}
	}
	if len(b.wildcards) == 0 {
		return nil, nil
	}
	// Check only prefixes ending at token boundaries, then validate the
	// full pattern so "*" and ">" retain their distinct semantics.
	for start := 0; start < len(channel); {
		for sub, bound := range b.wildcards[channel[:start]] {
			if (!verified || bound != conn) && sub.ctx.Err() == nil && sub.matches(channel) {
				return changed, err
			}
		}
		i := strings.IndexByte(channel[start:], '.')
		if i < 0 {
			break
		}
		start += i + 1
	}
	return nil, nil
}

func (b *Eventbus) waitRestored(ctx context.Context, conn *nats.Conn, channel string) error {
	if b.restored.Load() == conn {
		if verified, _ := b.replayStatus(conn); verified {
			return nil
		}
	}
	changed, err := b.restoring(conn, channel)
	if changed == nil {
		return err
	}
	wait, cancel := context.WithTimeout(ctx, b.opts.timeout)
	defer cancel()
	for changed != nil {
		select {
		case <-b.life.Context().Done():
			return errors.ErrIllegalOperation
		case <-wait.Done():
			return wait.Err()
		case <-changed:
			if conn.IsClosed() {
				return nats.ErrConnectionClosed
			}
			changed, err = b.restoring(conn, channel)
		}
	}
	return err
}

// Publish creates a new ID for each publish attempt.
func (b *Eventbus) Publish(ctx context.Context, topic string, payload any) error {
	return b.PublishWithID(ctx, topic, xuuid.UUID(), payload)
}

// PublishWithID preserves the supplied ID without deduplicating messages.
func (b *Eventbus) PublishWithID(ctx context.Context, topic, id string, payload any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.life.Context().Err() != nil {
		return errors.ErrIllegalOperation
	}
	// Payload marshaling may call Close. Admit only the SDK operation.
	raw, err := driver.Encode(topic, id, payload, time.Now())
	if err != nil {
		return err
	}
	if err = b.life.Begin(ctx); err != nil {
		return err
	}
	defer b.life.End()
	conn, err := b.connection(ctx)
	if err != nil {
		return err
	}
	channel := b.doMakeChannel(topic)
	if err = b.waitRestored(ctx, conn, channel); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return conn.Publish(channel, raw)
}

// Subscribe waits for the server to process the subscription.
func (b *Eventbus) Subscribe(ctx context.Context, topic string, handler eventbus.EventHandler, balance ...bool) (eventbus.Subscription, error) {
	// The legacy colon separator joins the first topic token to the prefix.
	// NATS wildcards must occupy an entire dot-delimited token.
	token, _, _ := strings.Cut(topic, ".")
	if handler == nil || topic == "" || !utf8.ValidString(topic) || (b.opts.prefix != "" && (token == "*" || token == ">")) {
		return nil, errors.ErrInvalidArgument
	}
	if err := b.life.Begin(ctx); err != nil {
		return nil, err
	}
	defer b.life.End()
	lifetime, cancel := context.WithCancel(b.life.Context())
	s := &subscription{
		eb: b, ctx: lifetime, cancel: cancel, done: make(chan struct{}),
		channel: b.doMakeChannel(topic), balance: len(balance) > 0 && balance[0],
		handler: driver.Adapt(handler),
	}
	sub, first, err := s.open(ctx)
	if err != nil {
		cancel()
		return nil, err
	}
	b.life.Go(func() { s.run(sub, first) })
	return s, nil
}

// Close stops subscriptions and releases resources owned by the bus.
func (b *Eventbus) Close() error {
	return b.life.Close(func() error {
		b.restored.Store(nil)
		if conn := b.current.Swap(nil); conn != nil {
			conn.Close()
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
