package eventbus

import (
	"context"

	"github.com/dobyte/due/v2/errors"
)

// ReliableEventHandler reports the outcome of a consumer-group delivery.
// A handler must respect cancellation, finish its work before returning nil,
// and tolerate redelivery of the same event ID.
type ReliableEventHandler func(context.Context, *Event) error

// ReliableSubscriber is optional. Reliable subscriptions always use a consumer group.
type ReliableSubscriber interface {
	SubscribeReliable(context.Context, string, ReliableEventHandler) (Subscription, error)
}

// IDPublisher preserves the caller's ID across publish attempts. It does not deduplicate.
type IDPublisher interface {
	PublishWithID(ctx context.Context, topic, id string, message any) error
}

// SubscribeReliable subscribes without falling back to best-effort delivery.
func SubscribeReliable(ctx context.Context, topic string, handler ReliableEventHandler) (Subscription, error) {
	if globalEventbus == nil {
		return nil, errors.ErrMissingEventbusInstance
	}
	if handler == nil {
		return nil, errors.ErrInvalidArgument
	}
	subscriber, ok := globalEventbus.(ReliableSubscriber)
	if !ok {
		return nil, errors.ErrUnsupportedEventbusOp
	}
	return subscriber.SubscribeReliable(ctx, topic, handler)
}

// PublishWithID publishes with a stable, nonempty business ID.
func PublishWithID(ctx context.Context, topic, id string, message any) error {
	if globalEventbus == nil {
		return errors.ErrMissingEventbusInstance
	}
	if id == "" {
		return errors.ErrInvalidArgument
	}
	publisher, ok := globalEventbus.(IDPublisher)
	if !ok {
		return errors.ErrUnsupportedEventbusOp
	}
	return publisher.PublishWithID(ctx, topic, id, message)
}
