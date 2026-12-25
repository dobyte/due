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
	subscriptions []*subscription // Ordered membership, with tombstones for removed slots.
	active        int
	snapshot      []*subscription // Immutable once exposed to dispatch.
}

// addSubscription adds a subscription.
func (c *consumer) addSubscription(topic string, handler eventbus.EventHandler) *subscription {
	sub := &subscription{topic: topic, handler: handler}

	c.rw.Lock()
	sub.index = len(c.subscriptions)
	c.subscriptions = append(c.subscriptions, sub)
	c.active++
	if c.snapshot != nil {
		// Existing readers only access elements within the old length.
		c.snapshot = append(c.snapshot, sub)
	}
	c.rw.Unlock()

	return sub
}

// delSubscription removes a subscription.
func (c *consumer) delSubscription(sub *subscription) (found bool, empty bool) {
	c.rw.Lock()
	defer c.rw.Unlock()

	if sub == nil || sub.index < 0 || sub.index >= len(c.subscriptions) || c.subscriptions[sub.index] != sub {
		return false, c.active == 0
	}
	c.subscriptions[sub.index] = nil
	c.snapshot = nil
	c.active--
	if c.active == 0 {
		c.subscriptions = nil
	} else if c.active <= len(c.subscriptions)/2 {
		// Geometric compaction bounds retained slots during subscription churn.
		live := make([]*subscription, 0, c.active)
		for _, s := range c.subscriptions {
			if s != nil {
				s.index = len(live)
				live = append(live, s)
			}
		}
		c.subscriptions = live
	}
	return true, c.active == 0
}

func (c *consumer) subscribers() []*subscription {
	c.rw.RLock()
	subs := c.snapshot
	c.rw.RUnlock()
	if subs != nil {
		return subs
	}

	c.rw.Lock()
	if c.snapshot == nil {
		c.snapshot = make([]*subscription, 0, c.active)
		for _, sub := range c.subscriptions {
			if sub != nil {
				c.snapshot = append(c.snapshot, sub)
			}
		}
	}
	subs = c.snapshot
	c.rw.Unlock()
	return subs
}

// dispatch dispatches an event.
func (c *consumer) dispatch(event *eventbus.Event) {
	subs := c.subscribers()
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
