package driver

import (
	"context"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/core/value"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
)

func TestDeliveryWorkerRetriesAndRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			w       DeliveryWorker
			jobs    chan delivery
			calls   int
			ctx     = t.Context()
			event   = &eventbus.Event{ID: "a", Payload: value.NewValue("abc")}
			start   = time.Now()
			handler = func(_ context.Context, e *eventbus.Event) error {
				calls++
				if e.ID != "a" || e.Payload.String() != "abc" {
					t.Error("handler observed edits from another attempt")
				}
				e.ID = "b"
				e.Payload.Bytes()[0] = 'x'
				switch calls {
				case 1:
					panic("retry")
				case 2:
					return errors.ErrInvalidArgument
				}
				return nil
			}
		)
		defer w.Close()
		if err := w.Deliver(ctx, handler, event, 3); err != nil || calls != 3 || time.Since(start) != 300*time.Millisecond {
			t.Fatal(calls, time.Since(start), err)
		}
		jobs = w.jobs
		if err := w.Deliver(ctx, handler, event, 1); err != nil || w.jobs != jobs {
			t.Fatal("worker was not reused", err)
		}
		if err := w.Deliver(ctx, func(context.Context, *eventbus.Event) error {
			runtime.Goexit()
			return nil
		}, event, 1); err == nil {
			t.Fatal("Goexit reported success")
		}
		if err := w.Deliver(ctx, handler, event, 1); err != nil || calls != 5 || jobs == w.jobs {
			t.Fatal("worker did not restart", calls, err)
		}
		w.Close()
	})
}

func TestDeliveryWorkerRetiresInterruptedCallback(t *testing.T) {
	for _, reason := range []string{"cancel", "ownership"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					w           DeliveryWorker
					ctx, cancel = context.WithCancel(t.Context())
					release     = make(chan struct{})
					ticks       = make(chan time.Time, 1)
					event       = &eventbus.Event{}
					first       = func(context.Context, *eventbus.Event) error {
						if reason == "cancel" {
							cancel()
						} else {
							ticks <- time.Now()
						}
						<-release
						return errors.ErrInvalidArgument
					}
				)
				defer cancel()
				defer w.Close()
				if reason == "cancel" {
					if err := w.Deliver(ctx, first, event, 1); !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				} else if ok, err := w.DeliverWithRenewal(ctx, first, event, 1, ticks, func() bool { return false }); ok || err != nil {
					t.Fatal(ok, err)
				}
				// The retired callback finishes while the next one is in flight.
				if err := w.Deliver(t.Context(), func(context.Context, *eventbus.Event) error {
					close(release)
					time.Sleep(time.Second)
					return nil
				}, event, 1); err != nil {
					t.Fatal("late result reached the next delivery", err)
				}
			})
		})
	}
}

func BenchmarkDeliveryWorker(b *testing.B) {
	var (
		w       DeliveryWorker
		ctx     = b.Context()
		event   = &eventbus.Event{Payload: value.NewValue("payload")}
		handler = func(context.Context, *eventbus.Event) error { return nil }
	)
	defer w.Close()
	for b.Loop() {
		if err := w.Deliver(ctx, handler, event, 1); err != nil {
			b.Fatal(err)
		}
	}
}
