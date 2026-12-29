package process

import (
	"context"
	"testing"
	"time"

	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/task"
)

func TestCloseAndEventIsolation(t *testing.T) {
	var (
		b       = NewEventbus()
		changed = make(chan struct{})
		got     = make(chan *eventbus.Event, 1)
		ctx     = t.Context()
	)
	if _, err := b.Subscribe(ctx, "a", nil); err == nil {
		t.Fatal("accepted nil handler")
	}
	if _, err := b.Subscribe(ctx, "a", func(e *eventbus.Event) { e.ID = "changed"; e.Payload.Value().([]byte)[0] = 'x'; close(changed) }); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Subscribe(ctx, "a", func(e *eventbus.Event) { <-changed; got <- e }); err != nil {
		t.Fatal(err)
	}
	if err := b.PublishWithID(ctx, "a", "id", []byte("ok")); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-got:
		if e.ID != "id" || e.Payload.String() != "ok" {
			t.Fatal(e)
		}
	case <-time.After(time.Second):
		t.Fatal("missing event")
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(ctx, "a", 1); err == nil {
		t.Fatal("published after close")
	}
	if _, err := b.Subscribe(ctx, "a", func(*eventbus.Event) {}); err == nil {
		t.Fatal("subscribed after close")
	}
}

// A synchronous pool models a blocked submit and guarantees the callback
// runs before dispatch can continue to the next subscriber.
type inlinePool struct{}

func (inlinePool) AddTask(fn func()) error { fn(); return nil }
func (inlinePool) Release()                {}

func TestReentrantUnsubscribe(t *testing.T) {
	task.SetPool(inlinePool{})
	defer task.SetPool(task.NewPool())
	var (
		sub  eventbus.Subscription
		b    = NewEventbus()
		done = make(chan error, 1)
	)
	defer b.Close()
	sub, _ = b.Subscribe(t.Context(), "a", func(*eventbus.Event) { done <- sub.Unsubscribe(context.Background()) })
	go func() { _ = b.Publish(t.Context(), "a", 1) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("dispatch held lock")
	}
}

func TestExplicitDefaultBalance(t *testing.T) {
	for _, balanced := range []bool{true, false} {
		var (
			b = NewEventbusWithDefaultBalance(balanced)
			h = func(*eventbus.Event) {}
		)
		if _, err := b.Subscribe(t.Context(), "a", h, !balanced); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Subscribe(t.Context(), "a", h); err == nil {
			t.Fatal("omitted mode inherited incompatible subscription")
		}
		if _, err := b.Subscribe(t.Context(), "b", h); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Subscribe(t.Context(), "b", h, balanced); err != nil {
			t.Fatal(err)
		}
		_ = b.Close()
	}
}
