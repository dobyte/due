package nats

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/nats-io/nats.go"
)

// Minimal loopback NATS peer with a one-subscription limit by default.
func startPeer(t *testing.T, addr string, limits ...int) string {
	t.Helper()
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() { _ = listener.Close(); wg.Wait() })
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			limit := 1
			if len(limits) > 0 {
				limit = limits[0]
				limits = limits[1:]
			}
			wg.Go(func() { servePeer(conn, limit) })
		}
	})
	return listener.Addr().String()
}

func servePeer(conn net.Conn, limit int) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	_, _ = fmt.Fprint(conn, "INFO {\"server_id\":\"test\",\"version\":\"2.10.0\",\"proto\":1,\"max_payload\":1048576}\r\n")
	var (
		subs   = make(map[string]string)
		reader = bufio.NewReader(conn)
	)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		switch fields[0] {
		case "PING":
			_, _ = fmt.Fprint(conn, "PONG\r\n")
		case "SUB":
			if strings.HasSuffix(fields[1], ":two-slots") {
				limit = 2
			}
			if len(subs) >= limit {
				limit = 1
				_, _ = fmt.Fprint(conn, "-ERR 'Maximum Subscriptions Exceeded'\r\n")
				continue
			}
			if strings.HasSuffix(fields[1], ":denied") {
				queue := ""
				if len(fields) == 4 {
					queue = " using queue \"queue\""
				}
				_, _ = fmt.Fprintf(conn, "-ERR 'Permissions Violation for Subscription to %q%s'\r\n", fields[1], queue)
				continue
			}
			subs[fields[len(fields)-1]] = fields[1]
		case "UNSUB":
			delete(subs, fields[1])
		case "PUB":
			n, err := strconv.Atoi(fields[len(fields)-1])
			if err != nil || n < 0 || n > 1048576 {
				return
			}
			payload := make([]byte, n+2)
			if _, err = io.ReadFull(reader, payload); err != nil {
				return
			}
			for sid, subject := range subs {
				if !strings.ContainsAny(subject, "*>") && subject != fields[1] {
					continue
				}
				_, _ = fmt.Fprintf(conn, "MSG %s %s %d\r\n", fields[1], sid, n)
				_, _ = conn.Write(payload)
			}
		}
	}
}

func TestExternalConnectionAndPanic(t *testing.T) {
	conn, err := nats.Connect("nats://" + startPeer(t, "127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var (
		b   = NewEventbus(WithConn(conn))
		got = make(chan string, 1)
	)
	defer b.Close()
	if _, err = b.Subscribe(t.Context(), "a", nil); err == nil {
		t.Fatal("accepted nil callback")
	}
	_, err = b.Subscribe(t.Context(), "a", func(e *eventbus.Event) {
		if e.ID == "first" {
			panic("bad callback")
		}
		got <- e.ID
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		if err = b.PublishWithID(t.Context(), "a", id, "value"); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case id := <-got:
		if id != "second" {
			t.Fatal(id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("consumer stopped")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = b.Publish(ctx, "a", 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err = b.Close(); err != nil {
		t.Fatal(err)
	}
	if conn.IsClosed() || conn.NumSubscriptions() != 0 {
		t.Fatal("wrong ownership or leaked subscriptions")
	}
	if err = b.Publish(t.Context(), "a", 1); err == nil {
		t.Fatal("publish after close")
	}
}

func TestRecoveryAfterFailedDial(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var (
		b    *Eventbus
		addr = listener.Addr().String()
	)
	_ = listener.Close()
	b = NewEventbus(WithUrl("nats://"+addr), WithTimeout(time.Second))
	defer b.Close()
	if err = b.Publish(t.Context(), "a", 1); err == nil {
		t.Fatal("expected failed dial")
	}
	startPeer(t, addr)
	time.Sleep(1100 * time.Millisecond)
	if err = b.Publish(t.Context(), "a", 1); err != nil {
		t.Fatal(err)
	}
}

func TestDeniedSubscription(t *testing.T) {
	addr := "nats://" + startPeer(t, "127.0.0.1:0")
	for _, external := range []bool{false, true} {
		var (
			b *Eventbus
			h = func(*eventbus.Event) {}
		)
		if external {
			conn, err := nats.Connect(addr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			b = NewEventbus(WithConn(conn))
		} else {
			b = NewEventbus(WithUrl(addr))
		}
		defer b.Close()
		for _, balance := range []bool{false, true} {
			if sub, err := b.Subscribe(t.Context(), "denied", h, balance); !errors.Is(err, nats.ErrPermissionViolation) || sub != nil {
				t.Fatal(external, balance, sub, err)
			}
		}
		if _, err := b.Subscribe(t.Context(), "allowed", h); err != nil {
			t.Fatal("stale permission error", err)
		}
	}
}

func TestOwnedTerminalCloseRestoresSubscriptions(t *testing.T) {
	var (
		b   = NewEventbus(WithUrl("nats://" + startPeer(t, "127.0.0.1:0")))
		got = make(chan string, 1)
	)
	defer b.Close()
	sub, err := b.Subscribe(t.Context(), "a", func(e *eventbus.Event) { got <- e.ID }, true)
	if err != nil {
		t.Fatal(err)
	}
	old := b.current.Load()
	old.Close()
	// No publish or new subscription should be needed to trigger recovery.
	for deadline := time.Now().Add(4 * time.Second); ; {
		if conn := b.current.Load(); conn != nil && conn != old && conn.NumSubscriptions() == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("subscription did not reconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err = b.PublishWithID(t.Context(), "a", "recovered", 1); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-got:
		if id != "recovered" {
			t.Fatal(id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing message after restoration")
	}
	if err = sub.Unsubscribe(t.Context()); err != nil {
		t.Fatal(err)
	}
	if b.current.Load().NumSubscriptions() != 0 {
		t.Fatal("original handle did not cancel replacement")
	}
}

func TestRepeatedSubscriptionLimitAndReleasedSlot(t *testing.T) {
	addr := "nats://" + startPeer(t, "127.0.0.1:0")
	for _, external := range []bool{false, true} {
		var (
			b *Eventbus
			h = func(*eventbus.Event) {}
		)
		if external {
			conn, err := nats.Connect(addr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			b = NewEventbus(WithConn(conn))
		} else {
			b = NewEventbus(WithUrl(addr))
		}
		defer b.Close()
		first, err := b.Subscribe(t.Context(), "first", h)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			if sub, err := b.Subscribe(t.Context(), "another", h, i%2 == 0); sub != nil || !errors.Is(err, nats.ErrMaxSubscriptionsExceeded) {
				t.Fatal("exceeded quota subscription appeared ready", external, i, sub, err)
			}
		}
		if err = first.Unsubscribe(t.Context()); err != nil {
			t.Fatal(err)
		}
		sub, err := b.Subscribe(t.Context(), "new", h)
		if external {
			if sub != nil || !errors.Is(err, nats.ErrMaxSubscriptionsExceeded) || !b.opts.conn.IsConnected() || b.opts.conn.Stats().Reconnects != 0 {
				t.Fatal("borrowed connection must remain untouched on ambiguous rejection", sub, err)
			}
		} else if err != nil || sub == nil {
			t.Fatal("idle owned connection did not recover", err)
		}
	}
}

func TestPublishImmediatelyAfterTerminalClose(t *testing.T) {
	var (
		b   = NewEventbus(WithUrl("nats://" + startPeer(t, "127.0.0.1:0")))
		got = make(chan string, 1)
	)
	defer b.Close()
	_, err := b.Subscribe(t.Context(), "a", func(e *eventbus.Event) { got <- e.ID })
	if err != nil {
		t.Fatal(err)
	}
	b.current.Load().Close()
	if err = b.PublishWithID(t.Context(), "a", "first", 1); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-got:
		if id != "first" {
			t.Fatal(id)
		}
	case <-time.After(time.Second):
		t.Fatal("lost first publish during recovery")
	}
}

func TestRecoveryWaitRespectsDeadlineAndTopic(t *testing.T) {
	var (
		b       = NewEventbus(WithUrl("nats://" + startPeer(t, "127.0.0.1:0")))
		started = make(chan struct{})
		release = make(chan struct{})
	)
	defer b.Close()
	defer close(release)
	_, err := b.Subscribe(t.Context(), "a.*", func(*eventbus.Event) { close(started); <-release })
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Publish(t.Context(), "a.one", 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("handler not running")
	}
	b.current.Load().Close()
	if err = b.Publish(t.Context(), "unrelated", 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err = b.Publish(ctx, "a.two", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("expected deadline while restoring", err)
	}
}

func TestSubjectMatchesEnvelopeIncludingWildcards(t *testing.T) {
	for _, topic := range []string{"reward.paid", "reward.*", "reward.>"} {
		var (
			b   = NewEventbus(WithUrl("nats://" + startPeer(t, "127.0.0.1:0")))
			got = make(chan string, 2)
		)
		defer b.Close()
		_, err := b.Subscribe(t.Context(), topic, func(e *eventbus.Event) { got <- e.Topic })
		if err != nil {
			t.Fatal(err)
		}
		raw, err := driver.Encode("reward.other", "wrong", 1, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err = b.current.Load().Publish(b.doMakeChannel("reward.paid"), raw); err != nil {
			t.Fatal(err)
		}
		if err = b.Publish(t.Context(), "reward.paid", 1); err != nil {
			t.Fatal(err)
		}
		select {
		case v := <-got:
			if v != "reward.paid" {
				t.Fatal("mismatched envelope delivered", topic, v)
			}
		case <-time.After(time.Second):
			t.Fatal("matching delivery lost", topic)
		}
	}
}

func TestLowerSubscriptionLimitDoesNotProduceFalseSuccess(t *testing.T) {
	var (
		b  = NewEventbus(WithUrl("nats://" + startPeer(t, "127.0.0.1:0")))
		fn = func(*eventbus.Event) {}
	)
	defer b.Close()
	first, err := b.Subscribe(t.Context(), "two-slots", fn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Subscribe(t.Context(), "second", fn); err != nil {
		t.Fatal(err)
	}
	// The peer reduces the limit to one after the first rejection.
	for i := range 2 {
		if sub, err := b.Subscribe(t.Context(), "third", fn); sub != nil || !errors.Is(err, nats.ErrMaxSubscriptionsExceeded) {
			t.Fatal("accepted subscription above current limit", i, sub, err)
		}
		if i == 0 {
			if err = first.Unsubscribe(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	if conn := b.current.Load(); conn.NumSubscriptions() != 1 || conn.Stats().Reconnects != 0 {
		t.Fatal("interrupted another subscription")
	}
}

type closeOnMarshal struct{ bus *Eventbus }

func (v closeOnMarshal) MarshalJSON() ([]byte, error) {
	return []byte("1"), v.bus.Close()
}

func TestCloseDuringPayloadMarshal(t *testing.T) {
	var (
		b    = NewEventbus(WithUrl("nats://" + startPeer(t, "127.0.0.1:0")))
		done = make(chan error, 1)
	)
	go func() { done <- b.Publish(t.Context(), "a", closeOnMarshal{bus: b}) }()
	select {
	case err := <-done:
		if !errors.Is(err, errors.ErrIllegalOperation) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close waited on its own encoder")
	}
}

func TestLeadingWildcardWithPrefix(t *testing.T) {
	for _, prefix := range []string{defaultPrefix, ""} {
		for _, pattern := range []string{"*.paid", ">"} {
			var (
				b   = NewEventbus(WithUrl("nats://"+startPeer(t, "127.0.0.1:0")), WithPrefix(prefix))
				got = make(chan string, 1)
			)
			defer b.Close()
			sub, err := b.Subscribe(t.Context(), pattern, func(e *eventbus.Event) { got <- e.Topic })
			if prefix != "" {
				if sub != nil || !errors.Is(err, errors.ErrInvalidArgument) {
					t.Fatal(pattern, err)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = b.Publish(t.Context(), "room.paid", 1); err != nil {
				t.Fatal(err)
			}
			select {
			case topic := <-got:
				if topic != "room.paid" {
					t.Fatal(topic)
				}
			case <-time.After(time.Second):
				t.Fatal(pattern)
			}
		}
	}
}

func TestReconnectQuotaAndRecovery(t *testing.T) {
	for _, external := range []bool{false, true} {
		t.Run(strconv.FormatBool(external), func(t *testing.T) {
			var (
				b    *Eventbus
				conn *nats.Conn
				addr = "nats://" + startPeer(t, "127.0.0.1:0", 2, 1, 2)
				got  = make(chan string, 2)
			)
			if external {
				var err error
				conn, err = nats.Connect(addr)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				b = NewEventbus(WithConn(conn))
			} else {
				b = NewEventbus(WithUrl(addr))
				conn = b.current.Load()
			}
			defer b.Close()
			for _, topic := range []string{"a", "b"} {
				if _, err := b.Subscribe(t.Context(), topic, func(e *eventbus.Event) { got <- e.Topic }); err != nil {
					t.Fatal(err)
				}
			}
			if err := conn.ForceReconnect(); err != nil {
				t.Fatal(err)
			}
			for until := time.Now().Add(3 * time.Second); !errors.Is(conn.LastError(), nats.ErrMaxSubscriptionsExceeded); {
				if time.Now().After(until) {
					t.Fatal("missing replay rejection")
				}
				time.Sleep(time.Millisecond)
			}
			for _, topic := range []string{"a", "b"} {
				if err := b.Publish(t.Context(), topic, 1); !errors.Is(err, nats.ErrMaxSubscriptionsExceeded) {
					t.Fatalf("unconfirmed subscription %q: %v", topic, err)
				}
			}
			if err := b.Publish(t.Context(), "unrelated", 1); err != nil {
				t.Fatal(err)
			}
			if external {
				time.Sleep(1100 * time.Millisecond)
				if conn.Stats().Reconnects != 1 {
					t.Fatal("borrowed connection reconnected by the bus")
				}
				if err := conn.ForceReconnect(); err != nil {
					t.Fatal(err)
				}
			}
			for until := time.Now().Add(4 * time.Second); conn.Stats().Reconnects < 2 || !conn.IsConnected(); {
				if time.Now().After(until) {
					t.Fatal("quota recovery not retried")
				}
				time.Sleep(time.Millisecond)
			}
			for _, topic := range []string{"a", "b"} {
				if err := b.Publish(t.Context(), topic, 2); err != nil {
					t.Fatal(err)
				}
				select {
				case v := <-got:
					if v != topic {
						t.Fatal(v)
					}
				case <-time.After(time.Second):
					t.Fatal("missing delivery after recovery", topic)
				}
			}
		})
	}
}
