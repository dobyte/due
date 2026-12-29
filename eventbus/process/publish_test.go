package process

import (
	"context"
	"strconv"
	"sync"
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

func TestSubscriptionSnapshotCompaction(t *testing.T) {
	var (
		c    consumer
		old  []*subscription
		live []*subscription
		last *subscription
		subs [64]*subscription
	)
	for i := range subs {
		subs[i] = c.addSubscription("a", nil)
	}
	old = c.subscribers()
	for i, sub := range subs {
		if i%2 == 0 {
			if found, empty := c.delSubscription(sub); !found || empty {
				t.Fatal(i, found, empty)
			}
		}
	}
	if len(c.subscriptions) != 32 {
		t.Fatal("membership was not compacted")
	}
	live = c.subscribers()
	last = c.addSubscription("a", nil)
	if found, _ := c.delSubscription(subs[0]); found {
		t.Fatal("stale handle removed another subscription")
	}
	if len(live) != 32 || len(c.subscribers()) != 33 || c.subscribers()[32] != last {
		t.Fatal("invalid subscription count or order after append")
	}
	for i, s := range subs {
		if old[i] != s || i%2 != 0 && live[i/2] != s {
			t.Fatal("changed snapshot", i)
		}
		if i%2 != 0 {
			if found, _ := c.delSubscription(s); !found {
				t.Fatal("lost subscription after compaction", i)
			}
		}
	}
	if found, empty := c.delSubscription(last); !found || !empty || len(c.subscribers()) != 0 {
		t.Fatal("membership did not drain")
	}
}

func TestConcurrentSubscriptionSnapshots(t *testing.T) {
	var (
		wg    sync.WaitGroup
		c     consumer
		first = c.addSubscription("a", nil)
	)
	for range 4 {
		wg.Go(func() {
			for range 200 {
				var (
					sub  = c.addSubscription("a", nil)
					subs = c.subscribers()
				)
				if ok, _ := c.delSubscription(sub); !ok || subs[0] != first {
					t.Error("lost subscription")
				}
				for _, s := range subs {
					if s == nil {
						t.Error("exposed empty slot")
					}
				}
			}
		})
	}
	wg.Wait()
	if len(c.subscribers()) != 1 {
		t.Fatal("stale subscriptions")
	}
}

func BenchmarkSubscriptionChurn(b *testing.B) {
	for _, n := range []int{128, 1024, 4096} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var (
				bus  = NewEventbus()
				subs = make([]eventbus.Subscription, n)
				ctx  = b.Context()
			)
			defer bus.Close()
			for b.Loop() {
				for i := range n {
					var err error
					subs[i], err = bus.Subscribe(ctx, "a", func(*eventbus.Event) {})
					if err != nil {
						b.Fatal(err)
					}
				}
				for _, sub := range subs {
					if err := sub.Unsubscribe(ctx); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}
