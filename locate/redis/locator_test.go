package redis_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/dobyte/due/locate/redis/v2"
	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/locate"
	red "github.com/redis/go-redis/v9"
	"go.uber.org/goleak"
)

func testLocator(t *testing.T) (*redis.Locator, *miniredis.Miniredis) {
	t.Helper()
	var (
		server  = miniredis.RunT(t)
		locator = redis.NewLocator(redis.WithAddrs(server.Addr()), redis.WithPrefix("test"), redis.WithDB(0))
	)
	t.Cleanup(func() { _ = locator.Close() })
	return locator, server
}

func TestIndependentNodeGroups(t *testing.T) {
	locator, _ := testLocator(t)
	ctx := t.Context()
	for _, group := range []string{"room", "chat"} {
		if err := locator.BindNode(ctx, 1, group, group+"1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := locator.UnbindNode(ctx, 1, "room", "room1"); err != nil {
		t.Fatal(err)
	}
	if nodes, err := locator.LocateNodes(ctx, 1); err != nil || len(nodes) != 1 || nodes["chat"] != "chat1" {
		t.Fatal(nodes, err)
	}
}

func waitSubscriptions(t *testing.T, server *miniredis.Miniredis, count int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(server.PubSubChannels("*")) != count {
		if time.Now().After(deadline) {
			t.Fatal("missing subscriptions")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestLocator_Watch(t *testing.T) {
	locator, server := testLocator(t)
	w, err := locator.Watch(t.Context(), cluster.Gate.String(), cluster.Node.String())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	waitSubscriptions(t, server, 2)
	const key = "test:locate:user:1:gate"
	if err := server.Set(key, "initial"); err != nil {
		t.Fatal(err)
	}
	server.SetTTL(key, time.Minute)
	for _, gid := range []string{"old", "new"} {
		if err := locator.BindGate(ctx, 1, gid); err != nil {
			t.Fatal(err)
		}
	}
	if server.TTL(key) != time.Minute {
		t.Fatal("lost gate TTL")
	}
	if err := locator.UnbindGate(ctx, 1, "old"); err != nil {
		t.Fatal(err)
	}
	if gid, err := locator.LocateGate(ctx, 1); gid != "new" || err != nil {
		t.Fatal(gid, err)
	}
	if err := locator.BindNode(ctx, 1, "room", "n"); err != nil {
		t.Fatal(err)
	}
	if err := locator.UnbindNode(ctx, 1, "room", "other"); err != nil {
		t.Fatal(err)
	}
	if err := locator.UnbindNode(ctx, 1, "room", "n"); err != nil {
		t.Fatal(err)
	}
	if err := locator.UnbindGate(ctx, 1, "new"); err != nil {
		t.Fatal(err)
	}
	defer context.AfterFunc(ctx, func() { _ = w.Stop() })()
	for _, want := range []locate.Event{
		{UID: 1, InsKind: cluster.Gate.String(), Type: locate.BindGate, InsID: "old"},
		{UID: 1, InsKind: cluster.Gate.String(), Type: locate.BindGate, InsID: "new"},
		{UID: 1, InsKind: cluster.Node.String(), Type: locate.BindNode, InsID: "n", InsName: "room"},
		{UID: 1, InsKind: cluster.Node.String(), Type: locate.UnbindNode, InsID: "n", InsName: "room"},
		{UID: 1, InsKind: cluster.Gate.String(), Type: locate.UnbindGate, InsID: "new"},
	} {
		got, err := w.Next()
		if err != nil || len(got) != 1 || *got[0] != want {
			t.Fatalf("want %+v, got %v, %v", want, got, err)
		}
	}
}

func TestIdleSubscriptionShutdown(t *testing.T) {
	for _, closeLocator := range []bool{false, true} {
		locator, server := testLocator(t)
		w, err := locator.Watch(t.Context(), cluster.Gate.String())
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		waitSubscriptions(t, server, 1)
		go func() {
			if closeLocator {
				done <- locator.Close()
			} else {
				done <- w.Stop()
			}
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			server.Close()
			t.Fatal("idle Receive blocked shutdown")
		}
		if _, err := w.Next(); err == nil {
			t.Fatal("watcher still active")
		}
	}
}

// Delaying the first write response used to delay its separate PUBLISH
// until after the second bind had already been observed.
type delayedWrite struct {
	started chan struct{}
	resume  chan struct{}
}

type pauseWrite struct{}

func (d *delayedWrite) DialHook(next red.DialHook) red.DialHook { return next }
func (d *delayedWrite) ProcessPipelineHook(next red.ProcessPipelineHook) red.ProcessPipelineHook {
	return next
}
func (d *delayedWrite) ProcessHook(next red.ProcessHook) red.ProcessHook {
	return func(ctx context.Context, cmd red.Cmder) error {
		err := next(ctx, cmd)
		if err == nil && ctx.Value(pauseWrite{}) != nil {
			switch cmd.Name() {
			case "evalsha", "eval", "set", "hset":
				close(d.started)
				<-d.resume
			}
		}
		return err
	}
}

func TestConcurrentBindEventOrder(t *testing.T) {
	var (
		server  = miniredis.RunT(t)
		client  = red.NewClient(&red.Options{Addr: server.Addr()})
		locator = redis.NewLocator(redis.WithClient(client))
		delay   = &delayedWrite{started: make(chan struct{}), resume: make(chan struct{})}
		done    = make(chan error, 1)
	)
	defer client.Close()
	defer locator.Close()
	client.AddHook(delay)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w, err := locator.Watch(ctx, cluster.Gate.String())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	waitSubscriptions(t, server, 1)
	go func() { done <- locator.BindGate(context.WithValue(ctx, pauseWrite{}, true), 1, "old") }()
	select {
	case <-delay.started:
	case <-ctx.Done():
		close(delay.resume)
		t.Fatal(ctx.Err())
	}
	err = locator.BindGate(ctx, 1, "new")
	close(delay.resume)
	if firstErr := <-done; firstErr != nil || err != nil {
		t.Fatal(firstErr, err)
	}
	defer context.AfterFunc(ctx, func() { _ = w.Stop() })()
	for _, want := range []string{"old", "new"} {
		if events, err := w.Next(); err != nil || len(events) != 1 || events[0].InsID != want {
			t.Fatal(want, events, err)
		}
	}
	if gid, err := locator.LocateGate(ctx, 1); err != nil || gid != "new" {
		t.Fatal(gid, err)
	}
}

type observedClient struct {
	red.UniversalClient
	subs chan *red.PubSub
}

func (c *observedClient) Subscribe(ctx context.Context, channels ...string) *red.PubSub {
	sub := c.UniversalClient.Subscribe(ctx, channels...)
	select {
	case c.subs <- sub:
	case <-ctx.Done():
	}
	return sub
}

func TestCloseAfterResubscribe(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	var (
		server = miniredis.RunT(t)
		client = &observedClient{
			UniversalClient: red.NewClient(&red.Options{Addr: server.Addr()}),
			subs:            make(chan *red.PubSub, 1),
		}
		locator = redis.NewLocator(redis.WithClient(client))
		done    = make(chan error, 1)
	)
	defer server.Close()
	defer client.Close()
	defer locator.Close()
	w, err := locator.Watch(t.Context(), cluster.Gate.String())
	if err != nil {
		t.Fatal(err)
	}
	waitSubscriptions(t, server, 1)
	if err := (<-client.subs).Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.subs:
	case <-time.After(3 * time.Second):
		t.Fatal("no replacement subscription")
	}
	waitSubscriptions(t, server, 1)
	go func() { done <- locator.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		server.Close()
		t.Fatal("replacement connection blocked shutdown")
	}
	if _, err := w.Next(); err == nil {
		t.Fatal("watch still active")
	}
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatal("injected client closed", err)
	}
}

func TestWatchWaitsForAcknowledgement(t *testing.T) {
	for _, cancelEarly := range []bool{true, false} {
		locator, m := testLocator(t)
		var (
			w       locate.Watcher
			started = make(chan struct{})
			pause   = make(chan struct{})
			resume  = sync.OnceFunc(func() { close(pause) })
			done    = make(chan error, 1)
		)
		defer resume()
		m.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
			if cmd == "SUBSCRIBE" {
				close(started)
				<-pause
			}
			return false
		})
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		go func() {
			var err error
			w, err = locator.Watch(ctx, cluster.Gate.String(), cluster.Node.String())
			done <- err
		}()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case err := <-done:
			t.Fatal("Watch returned before acknowledgement", err)
		case <-time.After(30 * time.Millisecond):
		}
		if cancelEarly {
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("Watch ignored cancellation")
			}
			resume()
			continue
		}
		resume()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		defer w.Stop()
		if len(m.PubSubChannels("*")) != 2 {
			t.Fatal("missing subscription on return")
		}
		if err := locator.BindGate(ctx, 1, "first"); err != nil {
			t.Fatal(err)
		}
		defer context.AfterFunc(ctx, func() { _ = w.Stop() })()
		if events, err := w.Next(); err != nil || len(events) != 1 || events[0].InsID != "first" {
			t.Fatal(events, err)
		}
	}
}

func TestWatchRecoversAfterRepeatedSubscriptionFailures(t *testing.T) {
	var (
		attempts atomic.Int32
		m        = miniredis.RunT(t)
		client   = &observedClient{UniversalClient: red.NewClient(&red.Options{Addr: m.Addr()}), subs: make(chan *red.PubSub, 10)}
		locator  = redis.NewLocator(redis.WithClient(client))
	)
	defer client.Close()
	defer locator.Close()
	m.Server().SetPreHook(func(p *server.Peer, cmd string, _ ...string) bool {
		if cmd == "SUBSCRIBE" {
			if n := attempts.Add(1); n > 1 && n <= 5 {
				p.WriteError("ERR temporary outage")
				return true
			}
		}
		return false
	})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	w, err := locator.Watch(ctx, cluster.Node.String())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	defer context.AfterFunc(ctx, func() { _ = w.Stop() })()
	if err := (<-client.subs).Close(); err != nil {
		t.Fatal(err)
	}
	aware := w.(interface {
		NextWithReset() ([]*locate.Event, bool, error)
	})
	if events, reset, err := aware.NextWithReset(); err != nil || !reset || len(events) != 0 || attempts.Load() < 6 {
		t.Fatal("missing reset after reconnection", events, reset, err, attempts.Load())
	}
	if err := locator.BindNode(ctx, 2, "room", "live"); err != nil {
		t.Fatal(err)
	}
	if events, err := w.Next(); err != nil || len(events) != 1 || events[0].InsID != "live" {
		t.Fatal(events, err)
	}
}

func TestWatchIsolatesEventsAndDiscardsBacklogOnStop(t *testing.T) {
	locator, _ := testLocator(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	first, err := locator.Watch(ctx, cluster.Gate.String())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Stop()
	second, err := locator.Watch(ctx, cluster.Gate.String())
	if err != nil {
		t.Fatal(err)
	}
	defer context.AfterFunc(ctx, func() { _ = locator.Close() })()
	for i := range 8 {
		if err := locator.BindGate(ctx, int64(i+1), "correct"); err != nil {
			t.Fatal(err)
		}
	}
	for range 8 {
		events, err := first.Next()
		if err != nil || len(events) != 1 {
			t.Fatal(events, err)
		}
		events[0].InsID = "changed"
	}
	if events, err := second.Next(); err != nil || len(events) != 1 || events[0].InsID != "correct" {
		t.Fatal("shared event", events, err)
	}
	if err := second.Stop(); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if events, err := second.Next(); !errors.Is(err, errors.ErrWatcherStopped) || len(events) != 0 {
			t.Fatal("event after stop", events, err)
		}
	}
}
