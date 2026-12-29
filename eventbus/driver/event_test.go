package driver

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/utils/xconv"
)

func TestEnvelopeValidation(t *testing.T) {
	raw, err := Encode("a", "id", "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e, err := Decode(raw)
	if err != nil || e.Payload.String() != "" || e.ID != "id" {
		t.Fatal(e, err)
	}
	for _, data := range []string{`{"topic":"new"}`, `{"id":"x","topic":"new","timestamp":1}`, `null`} {
		if _, err := Decode([]byte(data)); err == nil {
			t.Fatal("accepted incomplete event", data)
		}
	}
}

func TestRetryCopiesAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			err   error
			calls int
			event = &eventbus.Event{ID: "abc"}
		)
		err = Deliver(t.Context(), func(ctx context.Context, e *eventbus.Event) error {
			calls++
			if e.ID != "abc" {
				return errors.ErrInvalidMessage
			}
			e.ID = "changed"
			if calls == 1 {
				panic("first")
			}
			return nil
		}, event, 3)
		if err != nil || calls != 2 || event.ID != "abc" {
			t.Fatal(calls, event.ID, err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		err = Deliver(ctx, func(context.Context, *eventbus.Event) error {
			calls++
			cancel()
			return context.Canceled
		}, event, 3)
		synctest.Wait()
		if !errors.Is(err, context.Canceled) || calls != 3 {
			t.Fatal("canceled delivery retried", err, calls)
		}
	})
}

func TestConnectorOneRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			c       Connector
			wg      sync.WaitGroup
			calls   atomic.Int32
			ctx     = t.Context()
			connect = func() error {
				if calls.Add(1) == 1 {
					return errors.ErrConnectionClosed
				}
				time.Sleep(time.Second)
				return nil
			}
		)
		for range 3 {
			if err := c.Open(ctx, ctx, connect); !errors.Is(err, errors.ErrConnectionClosed) {
				t.Fatal(err)
			}
		}
		if calls.Load() != 1 {
			t.Fatal("failed initialization retried without cooldown")
		}
		time.Sleep(time.Second)
		for range 50 {
			wg.Go(func() {
				if err := c.Open(ctx, ctx, connect); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if calls.Load() != 2 {
			t.Fatal(calls.Load())
		}
	})
}

type invalidPayload struct {
	Excluded string `json:"-"`
}

func (invalidPayload) MarshalJSON() ([]byte, error) { return nil, errors.ErrInvalidMessage }

func TestEncodeFailsClosed(t *testing.T) {
	for _, v := range []any{invalidPayload{"excluded"}, make(chan int), []byte{0xff}, "\xfe"} {
		if raw, err := Encode("reward", "id", v, time.Now()); err == nil || raw != nil {
			t.Fatalf("encoded invalid data %q: %v", raw, err)
		}
	}
	for _, bad := range []string{"id\xff", "id\xfe"} {
		if _, err := Encode("reward", bad, 1, time.Now()); err == nil {
			t.Fatal("invalid ID")
		}
		if _, err := Encode(bad, "id", 1, time.Now()); err == nil {
			t.Fatal("invalid topic")
		}
	}
	if _, err := Decode([]byte("{\"id\":\"\xff\",\"topic\":\"a\",\"timestamp\":1,\"payload\":\"\"}")); err == nil {
		t.Fatal("invalid wire ID")
	}
}

func TestLegacyPayloadRepresentation(t *testing.T) {
	now := time.Now()
	for _, v := range []any{nil, []byte("ok"), "ok", true, 1, 1.25, now, &now, []int{1, 2}, struct{ N int }{1}} {
		raw, err := Encode("a", "id", v, now)
		if err != nil {
			t.Fatal(err)
		}
		e, err := Decode(raw)
		if err != nil || e.Payload.String() != xconv.String(v) {
			t.Fatal("payload changed", v, e, err)
		}
	}
}

func TestDeliveryReportsGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done := StartDelivery(t.Context(), func(context.Context, *eventbus.Event) error {
			runtime.Goexit()
			return nil
		}, &eventbus.Event{ID: "exit"}, 3)
		synctest.Wait()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("interrupted delivery reported success")
			}
		default:
			t.Fatal("reader left waiting after Goexit")
		}
	})
}
