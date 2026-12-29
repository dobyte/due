package kafka

import (
	"context"
	"slices"

	"github.com/dobyte/due/v2/eventbus"
)

type subscription struct {
	consumer *consumer
	wait     context.Context // non-nil until a pending subscription is activated
	ctx      context.Context
	cancel   context.CancelFunc
	handler  eventbus.ReliableEventHandler
}

func newSubscription(c *consumer, handler eventbus.ReliableEventHandler) *subscription {
	ctx, cancel := context.WithCancel(c.ctx)
	return &subscription{consumer: c, handler: handler, ctx: ctx, cancel: cancel}
}

func (s *subscription) Unsubscribe(_ context.Context) error {
	c := s.consumer
	c.eb.mu.Lock()
	s.cancel()
	if s.wait != nil {
		c.pending = slices.DeleteFunc(c.pending, func(other *subscription) bool { return s == other })
	}
	c.subs = slices.DeleteFunc(c.subs, func(other *subscription) bool { return s == other })
	c.snapshot = nil
	if len(c.subs) == 0 && len(c.pending) == 0 {
		c.cancel()
	}
	c.eb.mu.Unlock()
	// A handler can unsubscribe itself. Only the bus joins reader goroutines.
	return nil
}
