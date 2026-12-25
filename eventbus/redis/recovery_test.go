package redis

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/dobyte/due/v2/task"
	"github.com/redis/go-redis/v9"
)

func testBus(t *testing.T) (*Eventbus, *redis.Client, *miniredis.Miniredis) {
	t.Helper()
	var (
		m      = miniredis.RunT(t)
		client = redis.NewClient(&redis.Options{Addr: m.Addr()})
		b      = NewEventbus(WithClient(client), WithStaleDuration(time.Minute))
	)
	t.Cleanup(func() { _ = b.Close(); _ = client.Close() })
	return b, client, m
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	until := time.Now().Add(4 * time.Second)
	for !ok() {
		if time.Now().After(until) {
			t.Fatal("condition not satisfied")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSubscriptionReadyAndIsolated(t *testing.T) {
	b, client, m := testBus(t)
	var (
		pause   = make(chan struct{})
		resume  = sync.OnceFunc(func() { close(pause) })
		entered = make(chan struct{})
		changed = make(chan struct{})
		done    = make(chan error, 1)
		got     = make(chan string, 1)
	)
	defer resume()
	m.Server().SetPreHook(func(_ *server.Peer, cmd string, _ ...string) bool {
		if cmd == "SUBSCRIBE" {
			close(entered)
			<-pause
		}
		return false
	})
	go func() {
		_, err := b.Subscribe(t.Context(), "a", func(e *eventbus.Event) { e.ID = "bad"; close(changed) })
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("subscription not started")
	}
	select {
	case err := <-done:
		t.Fatal("returned before ACK", err)
	case <-time.After(30 * time.Millisecond):
	}
	resume()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := b.Subscribe(t.Context(), "a", func(e *eventbus.Event) { <-changed; got <- e.ID }); err != nil {
		t.Fatal(err)
	}
	if err := b.PublishWithID(t.Context(), "a", "order-1", 1); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-got:
		if id != "order-1" {
			t.Fatal(id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first event lost")
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(t.Context(), "a", 1); err == nil {
		t.Fatal("publish after close")
	}
	if _, err := b.Subscribe(t.Context(), "a", func(*eventbus.Event) {}, true); err == nil {
		t.Fatal("subscribe after close")
	}
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatal(err)
	}
}

func TestGroupRecoveryAndAcknowledgement(t *testing.T) {
	b, client, _ := testBus(t)
	var (
		calls   atomic.Int32
		second  atomic.Bool
		ctx     = t.Context()
		stream  = b.doMakeStream("a")
		group   = b.doMakeGroupID("a")
		started = make(chan struct{})
		release = make(chan struct{})
		resume  = sync.OnceFunc(func() { close(release) })
	)
	defer resume()
	if _, err := b.Subscribe(ctx, "a", nil, true); err == nil {
		t.Fatal("nil handler accepted")
	}
	_, err := b.SubscribeReliable(ctx, "a", func(ctx context.Context, e *eventbus.Event) error {
		if e.ID != "one" {
			second.Store(e.ID == "two")
			return nil
		}
		switch calls.Add(1) {
		case 1:
			panic("transient")
		case 2:
			return errors.ErrUnknownError
		case 3:
			close(started)
			<-release
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.PublishWithID(ctx, "a", "one", 123); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("handler never retried", calls.Load())
	}
	if pending, e := client.XPending(ctx, stream, group).Result(); e != nil || pending.Count != 1 {
		t.Fatal("early ack", pending, e)
	}
	resume()
	eventually(t, func() bool { return client.XPending(ctx, stream, group).Val().Count == 0 })
	if _, err = client.XGroupDestroy(ctx, stream, group).Result(); err != nil {
		t.Fatal(err)
	}
	if err = b.PublishWithID(ctx, "a", "two", 123); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return calls.Load() >= 4 && second.Load() })
	if n := client.XLen(ctx, b.key("dead", "a")).Val(); n != 0 {
		t.Fatal("unexpected dead letters", n)
	}
}

func TestRetriesAndDeadLetter(t *testing.T) {
	b, client, _ := testBus(t)
	var (
		calls  atomic.Int32
		ctx    = t.Context()
		stream = b.doMakeStream("a")
		group  = b.doMakeGroupID("a")
		dead   = b.key("dead", "a")
	)
	_, err := b.SubscribeReliable(ctx, "a", func(context.Context, *eventbus.Event) error { calls.Add(1); return errors.ErrUnknownError })
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Publish(ctx, "a", "payload"); err != nil {
		t.Fatal(err)
	}
	if err = client.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"payload": "bad"}}).Err(); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return client.XLen(ctx, dead).Val() == 2 && client.XPending(ctx, stream, group).Val().Count == 0
	})
	if calls.Load() != 3 {
		t.Fatal(calls.Load())
	}
}

func TestStaleReaderCannotAckNewOwner(t *testing.T) {
	b, client, _ := testBus(t)
	var (
		called bool
		id     string
		ctx    = t.Context()
		r      = &groupReader{consumer: newConsumer(b, topicKey{topic: "a", balance: true}), stream: b.doMakeStream("a"), group: b.doMakeGroupID("a"), name: "first"}
	)
	defer r.cancel()
	if err := r.create("$"); err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(ctx, "a", 1); err != nil {
		t.Fatal(err)
	}
	streams, err := client.XReadGroup(ctx, &redis.XReadGroupArgs{Group: r.group, Consumer: r.name, Streams: []string{r.stream, ">"}, Count: 1}).Result()
	if err != nil {
		t.Fatal(err)
	}
	id = streams[0].Messages[0].ID
	if !r.owned(ctx, id, "renew") {
		t.Fatal("cannot renew own entry")
	}
	if err := client.XClaim(ctx, &redis.XClaimArgs{Stream: r.stream, Group: r.group, Consumer: "other", Messages: []string{id}}).Err(); err != nil {
		t.Fatal(err)
	}
	r.subs = []*subscription{newSubscription(r.consumer, func(context.Context, *eventbus.Event) error { called = true; return nil })}
	r.process(streams[0].Messages[0])
	if called {
		t.Fatal("old owner entered handler")
	}
	if r.owned(ctx, id, "renew") || r.owned(ctx, id, "ack") {
		t.Fatal("stale reader changed ownership")
	}
}

type pagedClient struct {
	redis.UniversalClient
	starts []string
}

func (p *pagedClient) XAutoClaim(ctx context.Context, args *redis.XAutoClaimArgs) *redis.XAutoClaimCmd {
	p.starts = append(p.starts, args.Start)
	cmd := redis.NewXAutoClaimCmd(ctx)
	cmd.SetVal(nil, "112-0")
	return cmd
}

func (p *pagedClient) XReadGroup(context.Context, *redis.XReadGroupArgs) *redis.XStreamSliceCmd {
	return redis.NewXStreamSliceCmdResult(nil, redis.Nil)
}

func TestEmptyClaimPageAdvancesCursor(t *testing.T) {
	var (
		client = &pagedClient{}
		b      = NewEventbus(WithClient(client))
		r      = &groupReader{consumer: newConsumer(b, topicKey{topic: "a", balance: true}), cursor: "0-0"}
	)
	defer b.Close()
	defer r.cancel()
	for range 2 {
		if err := r.read(); !errors.Is(err, redis.Nil) {
			t.Fatal(err)
		}
	}
	if len(client.starts) != 2 || client.starts[0] != "0-0" || client.starts[1] != "112-0" {
		t.Fatal(client.starts)
	}
}

func TestPartialBroadcastKeepsID(t *testing.T) {
	b, client, m := testBus(t)
	var (
		partial *BroadcastError
		ctx     = t.Context()
	)
	m.Server().SetPreHook(func(p *server.Peer, cmd string, _ ...string) bool {
		if cmd == "PUBLISH" {
			p.WriteError("NOPERM publish")
			return true
		}
		return false
	})
	if err := b.PublishWithID(ctx, "a", "order-1", 1); !errors.As(err, &partial) || partial.ID != "order-1" {
		t.Fatal("expected partial success", err)
	}
	msgs, err := client.XRange(ctx, b.doMakeStream("a"), "-", "+").Result()
	if err != nil || len(msgs) != 1 {
		t.Fatal(msgs, err)
	}
	e, err := driver.Decode([]byte(msgs[0].Values["payload"].(string)))
	if err != nil || e.ID != partial.ID {
		t.Fatal(e, err)
	}
}

func TestFailedDeadLetterLeavesPending(t *testing.T) {
	b, client, m := testBus(t)
	var (
		attempted atomic.Bool
		ctx       = t.Context()
		stream    = b.doMakeStream("a")
		dead      = b.key("dead", "a")
	)
	m.Server().SetPreHook(func(_ *server.Peer, cmd string, args ...string) bool {
		if cmd == "XADD" && args[0] == dead {
			attempted.Store(true)
		}
		return false
	})
	if err := client.Set(ctx, dead, "wrong-type", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Subscribe(ctx, "a", func(*eventbus.Event) {}, true); err != nil {
		t.Fatal(err)
	}
	if err := client.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"payload": "bad"}}).Err(); err != nil {
		t.Fatal(err)
	}
	eventually(t, attempted.Load)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if pending, err := client.XPending(ctx, stream, b.doMakeGroupID("a")).Result(); err != nil || pending.Count != 1 {
		t.Fatal("lost failed dead letter", pending, err)
	}
}

func TestSlowDeliveryRenewsAndSurvivesTrim(t *testing.T) {
	b, client, m := testBus(t)
	var (
		renewed atomic.Int32
		ctx     = t.Context()
		stream  = b.doMakeStream("a")
		group   = b.doMakeGroupID("a")
		closed  = make(chan error, 1)
		release = make(chan struct{})
	)
	b.opts.staleDuration = 0
	m.Server().SetPreHook(func(_ *server.Peer, cmd string, args ...string) bool {
		if cmd == "XCLAIM" && args[4] != "0-0" {
			renewed.Add(1)
		}
		return false
	})
	_, err := b.SubscribeReliable(ctx, "a", func(ctx context.Context, e *eventbus.Event) error {
		select {
		case <-release:
			closed <- b.Close()
		case <-ctx.Done():
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Publish(ctx, "a", 1); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return renewed.Load() >= 2 })
	if err = b.Publish(ctx, "a", 2); err != nil {
		t.Fatal(err)
	}
	if n := client.XLen(ctx, stream).Val(); n != 2 {
		t.Fatal("trim removed active delivery", n)
	}
	close(release)
	select {
	case err = <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("callback waited for itself")
	}
	if pending, err := client.XPending(ctx, stream, group).Result(); err != nil || pending.Count != 1 {
		t.Fatal("closed consumer acknowledged unfinished work", pending, err)
	}
}

func TestReliableFirstSubscriptionReadsRetainedEntries(t *testing.T) {
	b, _, _ := testBus(t)
	var (
		ctx = t.Context()
		got = make(chan string, 1)
	)
	if err := b.PublishWithID(ctx, "a", "before", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SubscribeReliable(ctx, "a", func(_ context.Context, e *eventbus.Event) error {
		got <- e.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Subscribe(ctx, "a", func(*eventbus.Event) {}, true); !errors.Is(err, errors.ErrInvalidArgument) {
		t.Fatal("mixed group handlers", err)
	}
	select {
	case id := <-got:
		if id != "before" {
			t.Fatal(id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("retained entry skipped")
	}
}

// The callback runs before AddTask returns, simulating a pool with no spare workers.
type inlinePool struct {
	done chan struct{}
}

func (p inlinePool) AddTask(fn func()) error {
	defer close(p.done)
	fn()
	return nil
}

func (p inlinePool) Release() {}

func TestBroadcastCallbackCanCloseWithBlockingPool(t *testing.T) {
	b, _, _ := testBus(t)
	var (
		pool   = inlinePool{done: make(chan struct{})}
		closed = make(chan error, 1)
	)
	task.SetPool(pool)
	defer task.SetPool(task.NewPool())
	if _, err := b.Subscribe(t.Context(), "a", func(*eventbus.Event) {
		closed <- b.Close()
	}); err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(t.Context(), "a", "hello"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-pool.done:
		if err := <-closed; err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("broadcast close blocked on task submission")
	}
}

type restrictedClient struct {
	redis.UniversalClient
	denyClaim atomic.Bool
	denyRead  atomic.Bool
}

func (c *restrictedClient) XAutoClaim(ctx context.Context, a *redis.XAutoClaimArgs) *redis.XAutoClaimCmd {
	if !c.denyClaim.Load() {
		return c.UniversalClient.XAutoClaim(ctx, a)
	}
	cmd := redis.NewXAutoClaimCmd(ctx)
	cmd.SetErr(errors.New("NOPERM XAUTOCLAIM"))
	return cmd
}

func (c *restrictedClient) XReadGroup(ctx context.Context, a *redis.XReadGroupArgs) *redis.XStreamSliceCmd {
	if c.denyRead.Load() {
		return redis.NewXStreamSliceCmdResult(nil, errors.New("NOPERM XREADGROUP"))
	}
	return c.UniversalClient.XReadGroup(ctx, a)
}

func TestStartupPermissionsAndIndependentReads(t *testing.T) {
	b, cl, _ := testBus(t)
	var (
		ctx    = t.Context()
		client = &restrictedClient{UniversalClient: cl}
		got    = make(chan string, 1)
		fn     = func(_ context.Context, e *eventbus.Event) error { got <- e.ID; return nil }
	)
	b.opts.client = client
	for _, deny := range []*atomic.Bool{&client.denyClaim, &client.denyRead} {
		deny.Store(true)
		if sub, err := b.SubscribeReliable(ctx, "a", fn); err == nil || sub != nil {
			t.Fatal("accepted inaccessible group")
		}
		deny.Store(false)
	}
	if _, err := b.SubscribeReliable(ctx, "a", fn); err != nil {
		t.Fatal(err)
	}
	client.denyClaim.Store(true)
	for _, id := range []string{"first", "second"} {
		if err := b.PublishWithID(ctx, "a", id, 1); err != nil {
			t.Fatal(err)
		}
		select {
		case v := <-got:
			if v != id {
				t.Fatal(v)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("reclaim error blocked fresh messages")
		}
	}
}

func TestExpiredTerminalFailureSurvivesReaderRestart(t *testing.T) {
	b, cl, m := testBus(t)
	var (
		calls  atomic.Int32
		failed atomic.Bool
		ctx    = t.Context()
		dead   = b.key("dead", "a")
		stream = b.doMakeStream("a")
		group  = b.doMakeGroupID("a")
		fn     = func(context.Context, *eventbus.Event) error { calls.Add(1); return errors.ErrUnknownError }
	)
	b.opts.staleDuration = time.Second
	m.Server().SetPreHook(func(_ *server.Peer, cmd string, args ...string) bool {
		if cmd == "XADD" && args[0] == dead {
			failed.Store(true)
		}
		return false
	})
	if err := cl.Set(ctx, dead, "wrong-type", 0).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.SubscribeReliable(ctx, "a", fn); err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(ctx, "a", "failed"); err != nil {
		t.Fatal(err)
	}
	eventually(t, failed.Load)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cl.Del(ctx, dead).Err(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	m.SetTime(time.Now().Add(2 * claimIdle))
	restarted := NewEventbus(WithClient(cl), WithStaleDuration(time.Second))
	defer restarted.Close()
	if _, err := restarted.SubscribeReliable(ctx, "a", fn); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return cl.XLen(ctx, dead).Val() == 1 && cl.XPending(ctx, stream, group).Val().Count == 0
	})
	if calls.Load() != 3 {
		t.Fatal("repeated business delivery", calls.Load())
	}
}

func TestTrimSkipsPendingButRemovesExpiredHistory(t *testing.T) {
	b, cl, m := testBus(t)
	var (
		ctx    = t.Context()
		stream = b.doMakeStream("a")
		group  = b.doMakeGroupID("a")
	)
	m.SetTime(time.Now().Add(-3 * time.Minute))
	if err := cl.XGroupCreateMkStream(ctx, stream, group, "0").Err(); err != nil {
		t.Fatal(err)
	}
	for range 12 {
		if err := cl.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"payload": "old"}}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	msgs, err := cl.XReadGroup(ctx, &redis.XReadGroupArgs{Streams: []string{stream, ">"}, Group: group, Consumer: "stopped", Count: 1}).Result()
	if err != nil {
		t.Fatal(err)
	}
	m.SetTime(time.Now())
	if err = b.Publish(ctx, "a", 1); err != nil {
		t.Fatal(err)
	}
	left, err := cl.XRange(ctx, stream, "-", "+").Result()
	if err != nil || len(left) != 2 || left[0].ID != msgs[0].Messages[0].ID {
		t.Fatal("pending entry lost or history pinned", len(left), err)
	}
}

func TestCanceledHandlerDoesNotRetry(t *testing.T) {
	b, cl, _ := testBus(t)
	var (
		calls    atomic.Int32
		sub      eventbus.Subscription
		err      error
		ctx      = t.Context()
		canceled = make(chan struct{})
		ready    = make(chan struct{})
	)
	sub, err = b.SubscribeReliable(ctx, "a", func(ctx context.Context, _ *eventbus.Event) error {
		<-ready
		if calls.Add(1) == 1 {
			_ = sub.Unsubscribe(ctx)
			close(canceled)
		}
		return errors.ErrUnknownError
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.SubscribeReliable(ctx, "a", func(context.Context, *eventbus.Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
	close(ready)
	if err = b.Publish(ctx, "a", 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not run")
	}
	time.Sleep(400 * time.Millisecond)
	if calls.Load() != 1 || cl.XLen(ctx, b.key("dead", "a")).Val() != 0 {
		t.Fatal("retried removed handler", calls.Load())
	}
}

func TestDefaultTrimProtectsUnreadMessages(t *testing.T) {
	b, _, m := testBus(t)
	var (
		ctx     = t.Context()
		got     = make(chan string, 3)
		release = make(chan struct{})
		resume  = sync.OnceFunc(func() { close(release) })
	)
	defer resume()
	b.opts.staleDuration = 0
	_, err := b.SubscribeReliable(ctx, "a", func(_ context.Context, e *eventbus.Event) error {
		got <- e.ID
		if e.ID == "one" {
			<-release
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	m.SetTime(time.Now().Add(-3 * time.Second))
	for _, id := range []string{"one", "two", "three"} {
		if id == "three" {
			m.SetTime(time.Now())
		}
		if err = b.PublishWithID(ctx, "a", id, 1); err != nil {
			t.Fatal(err)
		}
		if id == "one" {
			eventually(t, func() bool { return len(got) == 1 })
		}
	}
	resume()
	for _, id := range []string{"one", "two", "three"} {
		select {
		case v := <-got:
			if v != id {
				t.Fatal("unexpected delivery", v, id)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("unread message trimmed", id)
		}
	}
}

type ownerFault struct {
	redis.UniversalClient
	op        string
	recovered atomic.Bool
	attempts  atomic.Int32
}

func (c *ownerFault) EvalSha(ctx context.Context, hash string, keys []string, args ...any) *redis.Cmd {
	if hash == ownerScript.Hash() && args[3] == c.op && !c.recovered.Load() {
		c.attempts.Add(1)
		return redis.NewCmdResult(nil, errors.New("injected script failure"))
	}
	return c.UniversalClient.EvalSha(ctx, hash, keys, args...)
}

func TestOwnershipErrorPausesReads(t *testing.T) {
	b, cl, _ := testBus(t)
	var (
		calls  atomic.Int32
		ctx    = t.Context()
		client = &ownerFault{UniversalClient: cl, op: "renew"}
	)
	b.opts.client = client
	if _, err := b.SubscribeReliable(ctx, "a", func(context.Context, *eventbus.Event) error { calls.Add(1); return nil }); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if err := b.Publish(ctx, "a", 1); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, func() bool { return client.attempts.Load() >= 2 })
	if p, err := cl.XPending(ctx, b.doMakeStream("a"), b.doMakeGroupID("a")).Result(); err != nil || p.Count != 1 || calls.Load() != 0 {
		t.Fatal("read beyond unverified owner", p, err, calls.Load())
	}
	client.recovered.Store(true)
	eventually(t, func() bool { return calls.Load() == 5 })
}

func TestDeadMarkerRetryAndExpiredRecovery(t *testing.T) {
	for _, restart := range []bool{false, true} {
		b, cl, m := testBus(t)
		var (
			calls  atomic.Int32
			ctx    = t.Context()
			client = &ownerFault{UniversalClient: cl, op: "dead"}
			fn     = func(context.Context, *eventbus.Event) error { calls.Add(1); return errors.ErrUnknownError }
		)
		b.opts.client = client
		if _, err := b.SubscribeReliable(ctx, "a", fn); err != nil {
			t.Fatal(err)
		}
		if err := b.Publish(ctx, "a", 1); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool { return client.attempts.Load() >= 2 })
		if restart {
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			m.SetTime(time.Now().Add(2 * claimIdle))
			next := NewEventbus(WithClient(cl), WithStaleDuration(time.Millisecond))
			defer next.Close()
			if _, err := next.SubscribeReliable(ctx, "a", fn); err != nil {
				t.Fatal(err)
			}
		} else {
			client.recovered.Store(true)
		}
		eventually(t, func() bool {
			return cl.XLen(ctx, b.key("dead", "a")).Val() == 1 && cl.XPending(ctx, b.doMakeStream("a"), b.doMakeGroupID("a")).Val().Count == 0
		})
		if calls.Load() != 3 {
			t.Fatal(calls.Load())
		}
	}
}

func TestTrimPassesFullPendingPage(t *testing.T) {
	b, cl, m := testBus(t)
	var (
		ctx    = t.Context()
		stream = b.doMakeStream("a")
		group  = b.doMakeGroupID("a")
		ids    = make([]string, 100)
	)
	m.SetTime(time.Now().Add(-4 * time.Minute))
	if err := cl.XGroupCreateMkStream(ctx, stream, group, "0").Err(); err != nil {
		t.Fatal(err)
	}
	for i := range ids {
		id, err := cl.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: map[string]any{"payload": "old"}}).Result()
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = id
	}
	if err := cl.XReadGroup(ctx, &redis.XReadGroupArgs{Streams: []string{stream, ">"}, Group: group, Consumer: "paused", Count: 100}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := cl.XAck(ctx, stream, group, ids[1:84]...).Err(); err != nil {
		t.Fatal(err)
	}
	m.SetTime(time.Now())
	for range 12 {
		if err := b.Publish(ctx, "a", 1); err != nil {
			t.Fatal(err)
		}
	}
	if n := cl.XLen(ctx, stream).Val(); n != 17+12 {
		t.Fatal("history pinned behind a full pending page", n)
	}
}

func TestWrongTopicAndMissingPayload(t *testing.T) {
	b, cl, _ := testBus(t)
	var (
		called atomic.Bool
		ctx    = t.Context()
		stream = b.doMakeStream("a")
		dead   = b.key("dead", "a")
		fn     = func(*eventbus.Event) { called.Store(true) }
	)
	raw, err := driver.Encode("other", "id", 123, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c := newConsumer(b, topicKey{topic: "a"})
	defer c.cancel()
	c.subs = []*subscription{newSubscription(c, driver.Adapt(fn))}
	pool := inlinePool{done: make(chan struct{})}
	task.SetPool(pool)
	defer task.SetPool(task.NewPool())
	c.dispatch(string(raw))
	if _, err = b.Subscribe(ctx, "a", fn, true); err != nil {
		t.Fatal(err)
	}
	for _, v := range []map[string]any{{"payload": raw}, {"body": "recover\x00me", "source": "original"}} {
		if err = cl.XAdd(ctx, &redis.XAddArgs{Stream: stream, Values: v}).Err(); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, func() bool { return cl.XLen(ctx, dead).Val() == 2 })
	messages, err := cl.XRange(ctx, dead, "-", "+").Result()
	if err != nil || called.Load() || messages[0].Values["payload"] != string(raw) || messages[1].Values["field:body"] != "recover\x00me" || messages[1].Values["field:source"] != "original" {
		t.Fatal("wrong routing or lost fields", called.Load(), messages, err)
	}
}

func TestDefaultTrimProtectsIdleGroupWithoutPending(t *testing.T) {
	b, cl, m := testBus(t)
	var (
		ctx    = t.Context()
		stream = b.doMakeStream("a")
	)
	b.opts.staleDuration = 0
	if err := cl.XGroupCreateMkStream(ctx, stream, b.doMakeGroupID("a"), "$").Err(); err != nil {
		t.Fatal(err)
	}
	m.SetTime(time.Now().Add(-time.Minute))
	if err := b.Publish(ctx, "a", 1); err != nil {
		t.Fatal(err)
	}
	m.SetTime(time.Now())
	if err := b.Publish(ctx, "a", 2); err != nil {
		t.Fatal(err)
	}
	if n := cl.XLen(ctx, stream).Val(); n != 2 {
		t.Fatal("unread history trimmed without pending", n)
	}
}

func TestFailedGroupStartupDoesNotAdvanceOrPinHistory(t *testing.T) {
	b, cl, _ := testBus(t)
	var (
		ctx    = t.Context()
		client = &restrictedClient{UniversalClient: cl}
		stream = b.doMakeStream("reward")
		got    = make(chan string, 1)
	)
	b.opts.client = client
	b.opts.staleDuration = 0
	if err := b.PublishWithID(ctx, "reward", "before", 1); err != nil {
		t.Fatal(err)
	}
	client.denyRead.Store(true)
	if _, err := b.Subscribe(ctx, "reward", func(*eventbus.Event) {}, true); err == nil {
		t.Fatal("denied read accepted")
	}
	if groups, err := cl.XInfoGroups(ctx, stream).Result(); err != nil || len(groups) != 0 {
		t.Fatal("orphan group", groups, err)
	}
	client.denyRead.Store(false)
	if _, err := b.SubscribeReliable(ctx, "reward", func(_ context.Context, e *eventbus.Event) error { got <- e.ID; return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-got:
		if id != "before" {
			t.Fatal(id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("failed balanced startup advanced the reliable group")
	}
}

func TestGroupCleanupProtectsOtherOwnersAndPending(t *testing.T) {
	b, cl, _ := testBus(t)
	var (
		ctx    = t.Context()
		stream = b.doMakeStream("a")
		group  = b.doMakeGroupID("a")
		reader = func(name string) *groupReader {
			r := &groupReader{consumer: newConsumer(b, topicKey{topic: "a", balance: true}), stream: stream, group: group, name: name}
			t.Cleanup(r.cancel)
			if err := r.create("0"); err != nil {
				t.Fatal(err)
			}
			return r
		}
	)
	first := reader("first")
	other := reader("other")
	if first.initialID == "" || other.initialID != "" {
		t.Fatal("ambiguous group ownership", first.initialID, other.initialID)
	}
	first.release(first.initialID)
	if list, err := cl.XInfoConsumers(ctx, stream, group).Result(); err != nil || len(list) != 1 || list[0].Name != "other" {
		t.Fatal("active reader removed", list, err)
	}
	other.release(other.initialID)
	if groups, err := cl.XInfoGroups(ctx, stream).Result(); err != nil || len(groups) != 1 || groups[0].Consumers != 0 {
		t.Fatal("existing group removed", groups, err)
	}
	if err := cl.XGroupDestroy(ctx, stream, group).Err(); err != nil {
		t.Fatal(err)
	}
	pending := reader("pending")
	if err := b.Publish(ctx, "a", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := pending.fresh(-1); err != nil {
		t.Fatal(err)
	}
	pending.release(pending.initialID)
	if p, err := cl.XPending(ctx, stream, group).Result(); err != nil || p.Count != 1 {
		t.Fatal("deleted pending", p, err)
	}
}

func TestGroupReadinessTracksFailedReadsAndCleansUp(t *testing.T) {
	b, cl, _ := testBus(t)
	var (
		ctx    = t.Context()
		client = &restrictedClient{UniversalClient: cl}
		fn     = func(context.Context, *eventbus.Event) error { return nil }
		stream = b.doMakeStream("a")
		group  = b.doMakeGroupID("a")
	)
	b.opts.client = client
	for range 3 {
		sub, err := b.SubscribeReliable(ctx, "a", fn)
		if err != nil {
			t.Fatal(err)
		}
		c := sub.(*subscription).consumer
		client.denyRead.Store(true)
		eventually(t, func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			return !c.available
		})
		wait, stop := context.WithTimeout(ctx, 30*time.Millisecond)
		denied, err := b.SubscribeReliable(wait, "a", fn)
		stop()
		if denied != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("unavailable reader accepted subscriber", denied, err)
		}
		client.denyRead.Store(false)
		next, err := b.SubscribeReliable(ctx, "a", fn)
		if err != nil {
			t.Fatal(err)
		}
		if err = next.Unsubscribe(ctx); err != nil {
			t.Fatal(err)
		}
		if err = sub.Unsubscribe(ctx); err != nil {
			t.Fatal(err)
		}
		eventually(t, func() bool {
			list, e := cl.XInfoConsumers(ctx, stream, group).Result()
			return e == nil && len(list) == 0
		})
	}
}

func TestPendingSubscriptionCannotConsumeReclaimedEntries(t *testing.T) {
	b, cl, _ := testBus(t)
	var (
		ctx             = t.Context()
		key             = topicKey{topic: "a", balance: true}
		c               = newConsumer(b, key)
		reader          = &groupReader{consumer: c, stream: b.doMakeStream("a"), group: b.doMakeGroupID("a"), name: "reader", cursor: "0-0"}
		existing, added atomic.Int32
		done            = make(chan error, 1)
	)
	defer c.cancel()
	c.mode = driver.Reliable
	b.consumers[key] = c
	c.signalReady()
	sub, err := b.SubscribeReliable(ctx, "a", func(context.Context, *eventbus.Event) error { existing.Add(1); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if err = reader.create("0"); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if err = b.Publish(ctx, "a", i); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = cl.XReadGroup(ctx, &redis.XReadGroupArgs{Group: reader.group, Consumer: "other", Streams: []string{reader.stream, ">"}, Count: 2, Block: -1}).Result(); err != nil {
		t.Fatal(err)
	}
	c.markUnavailable()
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, err := b.SubscribeReliable(wait, "a", func(context.Context, *eventbus.Event) error { added.Add(1); return nil })
		done <- err
	}()
	eventually(t, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return len(c.pending) == 1 })
	// Reclaim without sleeping for the production idle interval.
	messages, _, err := cl.XAutoClaim(ctx, &redis.XAutoClaimArgs{Stream: reader.stream, Group: reader.group, Consumer: reader.name, Start: "0-0", Count: 2}).Result()
	if err != nil || len(messages) != 2 {
		t.Fatal(messages, err)
	}
	reader.processBatch(messages, nil)
	cancel()
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if existing.Load() != 2 || added.Load() != 0 || len(c.pending) != 0 {
		t.Fatal(existing.Load(), added.Load(), len(c.pending))
	}
	if p, err := cl.XPending(ctx, reader.stream, reader.group).Result(); err != nil || p.Count != 0 {
		t.Fatal(p, err)
	}
	if err = sub.Unsubscribe(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIndependentStreamPrefix(t *testing.T) {
	b, client, _ := testBus(t)
	var (
		legacy   = NewEventbus(WithClient(client), WithPrefix(""))
		isolated = NewEventbus(WithClient(client), WithPrefix(""), WithStreamPrefix("orders"))
		got      = make(chan string, 2)
	)
	defer legacy.Close()
	defer isolated.Close()
	if legacy.doMakeStream("paid") != b.doMakeStream("paid") || legacy.doMakeGroupID("paid") != b.doMakeGroupID("paid") {
		t.Fatal("legacy keys changed")
	}
	if isolated.doMakeChannel("paid") != "paid" || isolated.doMakeStream("paid") != "orders:stream:paid" || isolated.doMakeGroupID("paid") != "orders:queue:paid" || isolated.key("dead", "paid") != "orders:dead:paid" {
		t.Fatal("incorrect isolated keys")
	}
	if err := isolated.PublishWithID(t.Context(), "paid", "separate", 1); err != nil {
		t.Fatal(err)
	}
	if err := b.PublishWithID(t.Context(), "paid", "original", 1); err != nil {
		t.Fatal(err)
	}
	for bus, want := range map[*Eventbus]string{b: "original", isolated: "separate"} {
		if _, err := bus.SubscribeReliable(t.Context(), "paid", func(_ context.Context, e *eventbus.Event) error { got <- e.ID; return nil }); err != nil {
			t.Fatal(err)
		}
		select {
		case id := <-got:
			if id != want {
				t.Fatalf("want %s, got %s", want, id)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("missing retained event")
		}
	}
}

func TestBroadcastSnapshot(t *testing.T) {
	var (
		old       []*subscription
		again     []*subscription
		remaining []*subscription
		current   []*subscription
		b, _, _   = testBus(t)
		c         = newConsumer(b, topicKey{topic: "a"})
		one       = newSubscription(c, nil)
		two       = newSubscription(c, nil)
		three     = newSubscription(c, nil)
		add       = func(sub *subscription) {
			t.Helper()
			b.mu.Lock()
			err := c.subscribeLocked(t.Context(), sub)
			b.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
		}
	)
	defer c.cancel()
	c.signalReady()
	add(one)
	add(two)
	old = c.subscriptions()
	again = c.subscriptions()
	if len(old) != 2 || len(again) != 2 || &old[0] != &again[0] {
		t.Fatal("snapshot was not reused")
	}
	if err := one.Unsubscribe(t.Context()); err != nil {
		t.Fatal(err)
	}
	remaining = c.subscriptions()
	if len(remaining) != 1 || remaining[0] != two {
		t.Fatal("removed subscription still visible")
	}
	add(three)
	current = c.subscriptions()
	if len(current) != 2 || current[0] != two || current[1] != three || old[0] != one || old[1] != two {
		t.Fatal("unexpected mutation of broadcast snapshot")
	}
}
