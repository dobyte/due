package redis

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/task"
	"github.com/redis/go-redis/v9"
)

type consumer struct {
	eb     *Eventbus
	key    topicKey
	mode   driver.Mode
	ctx    context.Context
	cancel context.CancelFunc
	// All subscription and readiness changes are protected by eb.mu.
	subs      []*subscription
	snapshot  []*subscription // Immutable broadcast view, guarded by eb.mu.
	pending   []*subscription // waiting for activation, guarded by eb.mu
	ready     chan struct{}
	startErr  error
	connected bool
	available bool
	index     uint64
}

func newConsumer(b *Eventbus, key topicKey) *consumer {
	ctx, cancel := context.WithCancel(b.life.Context())
	return &consumer{eb: b, key: key, ctx: ctx, cancel: cancel, ready: make(chan struct{})}
}

func (c *consumer) run() {
	defer c.cancel()
	if c.key.balance {
		c.watchGroup()
		return
	}
	delay := 100 * time.Millisecond
	for c.ctx.Err() == nil {
		connected, err := c.listen()
		if c.ctx.Err() != nil {
			return
		}
		if !connected && c.failInitial(err) {
			return
		}
		if connected {
			delay = 100 * time.Millisecond
		}
		log.Warnf("Redis subscription %s interrupted, retrying in %v: %v", c.key.topic, delay, err)
		if !driver.Wait(c.ctx, delay) {
			return
		}
		delay = min(2*delay, 10*time.Second)
	}
}

func (c *consumer) signalReady() {
	c.eb.mu.Lock()
	if !c.available {
		c.connected = true
		c.available = true
		c.activateLocked()
	}
	c.eb.mu.Unlock()
}

func (c *consumer) markUnavailable() {
	c.eb.mu.Lock()
	if c.available {
		c.available = false
		c.ready = make(chan struct{})
	}
	c.eb.mu.Unlock()
}

// Activate before the first dispatch, while holding eb.mu. A timeout
// after this point cannot turn an already delivered subscription into an error.
func (c *consumer) activateLocked() {
	for _, sub := range c.pending {
		if sub.wait.Err() == nil && c.ctx.Err() == nil {
			sub.wait = nil
			c.subs = append(c.subs, sub)
			c.snapshot = nil
		}
	}
	c.pending = nil
	close(c.ready)
}

// Caller holds eb.mu. Pending subscriptions keep the reader alive but
// cannot receive messages from other partitions or reclaimed entries.
func (c *consumer) subscribeLocked(ctx context.Context, sub *subscription) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.startErr != nil {
		return c.startErr
	}
	if c.ctx.Err() != nil {
		return errors.ErrIllegalOperation
	}
	ready := c.ready
	select {
	case <-ready:
		c.subs = append(c.subs, sub)
		c.snapshot = nil
		return nil
	default:
	}
	sub.wait = ctx
	c.pending = append(c.pending, sub)
	c.eb.mu.Unlock()
	select {
	case <-ready:
	case <-ctx.Done():
	case <-c.ctx.Done():
	}
	c.eb.mu.Lock()
	if sub.wait == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.startErr != nil {
		return c.startErr
	}
	return errors.ErrIllegalOperation
}

func (c *consumer) failInitial(err error) bool {
	c.eb.mu.Lock()
	defer c.eb.mu.Unlock()
	if c.connected {
		return false
	}
	c.startErr = err
	if c.eb.consumers[c.key] == c {
		delete(c.eb.consumers, c.key)
	}
	close(c.ready)
	return true
}

// One connection per broadcast topic keeps overlapping subscribe/unsubscribe
// generations independent. Receive must be interrupted by closing the socket.
func (c *consumer) listen() (bool, error) {
	ctx, cancel := context.WithTimeout(c.ctx, 5*time.Second)
	defer cancel()
	var (
		channel  = c.eb.doMakeChannel(c.key.topic)
		sub      = c.eb.opts.client.Subscribe(ctx)
		closeSub = sync.OnceFunc(func() { _ = sub.Close() })
		detach   = context.AfterFunc(ctx, closeSub)
	)
	defer closeSub()
	defer detach()
	if err := sub.Subscribe(ctx, channel); err != nil {
		return false, err
	}
	for {
		reply, err := sub.Receive(ctx)
		if err != nil {
			return false, err
		}
		ack, ok := reply.(*redis.Subscription)
		if ok && ack.Kind == "subscribe" && ack.Channel == channel {
			break
		}
	}
	if !detach() {
		return false, ctx.Err()
	}
	cancel()
	defer context.AfterFunc(c.ctx, closeSub)()
	c.signalReady()
	for {
		reply, err := sub.Receive(c.ctx)
		if err != nil {
			c.markUnavailable()
			return true, err
		}
		if msg, ok := reply.(*redis.Message); ok {
			c.dispatch(msg.Payload)
		}
	}
}

func (c *consumer) subscriptions() []*subscription {
	c.eb.mu.Lock()
	if c.snapshot == nil {
		c.snapshot = slices.Clone(c.subs)
	}
	subs := c.snapshot
	c.eb.mu.Unlock()
	return subs
}

func (c *consumer) dispatch(raw string) {
	event, err := driver.DecodeString(raw)
	if err == nil && event.Topic != c.key.topic {
		log.Errorf("Redis event topic %q does not match subscription %q", event.Topic, c.key.topic)
		return
	}
	if err != nil {
		log.Errorf("invalid Redis event: %v", err)
		return
	}
	var (
		submitted chan struct{}
		subs      = c.subscriptions()
	)
	if len(subs) == 0 {
		return
	}
	submitted = make(chan struct{})
	// A blocking task pool may be waiting on a callback that calls Close.
	// Keep at most one batch of submissions outstanding per reader.
	go func() {
		defer close(submitted)
		for _, sub := range subs {
			if c.ctx.Err() != nil {
				return
			}
			task.Add(func() { _ = driver.Invoke(sub.ctx, sub.handler, event) })
		}
	}()
	select {
	case <-submitted:
	case <-c.ctx.Done():
	}
}
