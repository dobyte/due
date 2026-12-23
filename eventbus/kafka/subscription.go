package kafka

import (
	"context"
	"slices"

	"github.com/dobyte/due/v2/eventbus"
)

type subscription struct {
	consumer *consumer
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
	c.subs = slices.DeleteFunc(c.subs, func(other *subscription) bool { return s == other })
	if len(c.subs) == 0 {
		c.cancel()
	}
	c.eb.mu.Unlock()
	// A handler can unsubscribe itself. Only the bus joins reader goroutines.
	return nil
}
