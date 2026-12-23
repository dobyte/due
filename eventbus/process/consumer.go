package process

import (
	"bytes"
	"sync"

	"github.com/dobyte/due/v2/core/value"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/task"
	"github.com/dobyte/due/v2/utils/xrand"
)

type consumer struct {
	balance       bool
	rw            sync.RWMutex
	subscriptions []*subscription
}

// addSubscription adds a subscription.
func (c *consumer) addSubscription(topic string, handler eventbus.EventHandler) *subscription {
	sub := &subscription{topic: topic, handler: handler}

	c.rw.Lock()
	c.subscriptions = append(c.subscriptions, sub)
	c.rw.Unlock()

	return sub
}

// delSubscription removes a subscription.
func (c *consumer) delSubscription(sub *subscription) (found bool, empty bool) {
	c.rw.Lock()
	defer c.rw.Unlock()

	subscriptions := make([]*subscription, 0, len(c.subscriptions))
	for _, s := range c.subscriptions {
		if s == sub {
			found = true
		} else {
			subscriptions = append(subscriptions, s)
		}
	}
	c.subscriptions = subscriptions

	return found, len(c.subscriptions) == 0
}

// dispatch dispatches an event.
func (c *consumer) dispatch(event *eventbus.Event) {
	// Removal replaces the slice; append never changes existing elements.
	c.rw.RLock()
	subs := c.subscriptions
	c.rw.RUnlock()
	if c.balance && len(subs) > 0 {
		i := xrand.IntR(0, len(subs)-1)
		subs = subs[i : i+1]
	}
	for _, sub := range subs {
		if sub.handler == nil {
			continue
		}
		copyEvent := *event
		if event.Payload != nil {
			if buf, ok := event.Payload.Value().([]byte); ok {
				copyEvent.Payload = value.NewValue(bytes.Clone(buf))
			}
		}
		task.Add(func() { sub.handler(&copyEvent) })
	}
}
