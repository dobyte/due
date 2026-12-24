package process

import (
	"context"
	"testing"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
)

func TestPublishIDValidation(t *testing.T) {
	var (
		first string
		bus   = NewEventbus()
		ctx   = t.Context()
		ids   = make(chan string, 2)
	)
	defer bus.Close()
	for _, id := range []string{"", "\xff"} {
		if err := bus.PublishWithID(ctx, "reward", id, 1); !errors.Is(err, errors.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := bus.PublishWithID(canceled, "", "", 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := bus.Subscribe(ctx, "reward", func(e *eventbus.Event) { ids <- e.ID }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := bus.Publish(ctx, "reward", 1); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		select {
		case id := <-ids:
			if id == "" || id == first {
				t.Fatal("invalid generated ID", id)
			}
			first = id
		case <-time.After(time.Second):
			t.Fatal("missing event")
		}
	}
}

func BenchmarkPublishNoSubscribers(b *testing.B) {
	var (
		bus = NewEventbus()
		ctx = b.Context()
	)
	defer bus.Close()
	for b.Loop() {
		bus.Publish(ctx, "order.paid", "payload")
	}
}
