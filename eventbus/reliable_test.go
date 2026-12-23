package eventbus

import (
	"context"
	"testing"

	"github.com/dobyte/due/v2/errors"
)

type reliableBus struct {
	mockEventbus
	handler ReliableEventHandler
}

func (b *reliableBus) SubscribeReliable(_ context.Context, _ string, h ReliableEventHandler) (Subscription, error) {
	b.handler = h
	return b.subscription, nil
}

func (b *reliableBus) PublishWithID(ctx context.Context, topic, id string, _ any) error {
	return b.handler(ctx, &Event{ID: id, Topic: topic})
}

func TestOptionalOperations(t *testing.T) {
	var (
		previous = globalEventbus
		ctx      = t.Context()
		legacy   = &mockEventbus{}
		b        = &reliableBus{}
		handler  = func(_ context.Context, e *Event) error {
			if e.ID != "order" || e.Topic != "paid" {
				t.Fatal(e)
			}
			return errors.ErrUnknownError
		}
	)
	defer func() { globalEventbus = previous }()
	globalEventbus = nil
	if err := PublishWithID(ctx, "paid", "order", 1); !errors.Is(err, errors.ErrMissingEventbusInstance) {
		t.Fatal(err)
	}
	globalEventbus = legacy
	if _, err := SubscribeReliable(ctx, "paid", handler); !errors.Is(err, errors.ErrUnsupportedEventbusOp) {
		t.Fatal(err)
	}
	if err := PublishWithID(ctx, "paid", "order", 1); !errors.Is(err, errors.ErrUnsupportedEventbusOp) {
		t.Fatal(err)
	}
	if legacy.publishCalls != 0 || legacy.subscribeCalls != 0 {
		t.Fatal("silently downgraded delivery")
	}
	globalEventbus = b
	b.subscription = &mockSubscription{}
	if _, err := SubscribeReliable(ctx, "paid", nil); !errors.Is(err, errors.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if sub, err := SubscribeReliable(ctx, "paid", handler); err != nil || sub != b.subscription {
		t.Fatal(sub, err)
	}
	if err := PublishWithID(ctx, "paid", "", 1); !errors.Is(err, errors.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if err := PublishWithID(ctx, "paid", "order", 1); !errors.Is(err, errors.ErrUnknownError) {
		t.Fatal(err)
	}
}
