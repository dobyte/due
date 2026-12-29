package process

import (
	"context"

	"github.com/dobyte/due/v2/eventbus"
)

type subscription struct {
	eb      *Eventbus
	topic   string
	handler eventbus.EventHandler
	index   int // Membership slot, guarded by consumer.rw.
}

// Unsubscribe cancels the subscription.
func (s *subscription) Unsubscribe(_ context.Context) error {
	return s.eb.unsubscribe(s.topic, s)
}
