package process

import (
	"context"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dobyte/due/v2/core/value"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/eventbus/internal"
	"github.com/dobyte/due/v2/utils/xuuid"
)

type Eventbus struct {
	closed         bool
	defaultBalance *bool
	rw             sync.RWMutex
	consumers      map[string]*consumer
}

func NewEventbus() *Eventbus {
	eb := &Eventbus{}
	eb.consumers = make(map[string]*consumer)

	return eb
}

// NewEventbusWithDefaultBalance treats an omitted balance argument exactly
// like the supplied value, even if another subscriber created the topic first.
// NewEventbus retains the historical inherit-on-omission behavior.
func NewEventbusWithDefaultBalance(balance bool) *Eventbus {
	eb := NewEventbus()
	eb.defaultBalance = &balance
	return eb
}

// Publish publishes an event.
func (eb *Eventbus) Publish(ctx context.Context, topic string, payload any) error {
	return eb.publish(ctx, topic, nil, payload)
}

// PublishWithID preserves the event ID supplied by the publisher.
func (eb *Eventbus) PublishWithID(ctx context.Context, topic, id string, payload any) error {
	return eb.publish(ctx, topic, &id, payload)
}

// A nil ID requests generation only when a consumer exists.
func (eb *Eventbus) publish(ctx context.Context, topic string, supplied *string, payload any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if topic == "" || !utf8.ValidString(topic) {
		return errors.ErrInvalidArgument
	}
	if supplied != nil && (*supplied == "" || !utf8.ValidString(*supplied)) {
		return errors.ErrInvalidArgument
	}
	eb.rw.RLock()
	if eb.closed {
		eb.rw.RUnlock()
		return errors.ErrIllegalOperation
	}
	c, ok := eb.consumers[topic]
	eb.rw.RUnlock()
	if !ok {
		return nil
	}
	var id string
	if supplied == nil {
		id = xuuid.UUID()
	} else {
		id = *supplied
	}

	c.dispatch(&internal.Event{
		ID:        id,
		Topic:     topic,
		Payload:   value.NewValue(payload),
		Timestamp: time.Now(),
	})

	return nil
}

// Subscribe subscribes to an event.
func (eb *Eventbus) Subscribe(ctx context.Context, topic string, handler eventbus.EventHandler, balance ...bool) (eventbus.Subscription, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(balance) == 0 && eb.defaultBalance != nil {
		balance = []bool{*eb.defaultBalance}
	}
	if handler == nil || topic == "" || !utf8.ValidString(topic) {
		return nil, errors.ErrInvalidArgument
	}
	eb.rw.Lock()
	defer eb.rw.Unlock()
	if eb.closed {
		return nil, errors.ErrIllegalOperation
	}

	c, ok := eb.consumers[topic]
	if ok {
		if len(balance) > 0 && balance[0] != c.balance {
			return nil, errors.ErrInvalidArgument
		}
	} else {
		c = &consumer{balance: len(balance) > 0 && balance[0], subscriptions: make([]*subscription, 0, 1)}
		eb.consumers[topic] = c
	}

	sub := c.addSubscription(topic, handler)
	sub.eb = eb

	return sub, nil
}

// unsubscribe cancels a subscription.
func (eb *Eventbus) unsubscribe(topic string, sub *subscription) error {
	eb.rw.Lock()
	defer eb.rw.Unlock()

	c, ok := eb.consumers[topic]
	if !ok {
		return errors.ErrIllegalOperation
	}

	found, empty := c.delSubscription(sub)
	if !found {
		return errors.ErrIllegalOperation
	}

	if empty {
		delete(eb.consumers, topic)
	}

	return nil
}

// Close stops listening.
func (eb *Eventbus) Close() error {
	eb.rw.Lock()
	eb.closed = true
	clear(eb.consumers)
	eb.rw.Unlock()
	return nil
}
