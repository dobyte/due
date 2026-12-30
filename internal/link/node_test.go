package link

import (
	"context"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/node"
	"github.com/dobyte/due/v2/registry"
)

// triggerRecord records the arguments of one event trigger.
type triggerRecord struct {
	gid   string
	cid   int64
	uid   int64
	event cluster.Event
}

// mockProvider is a test service provider that captures event triggers.
type mockProvider struct {
	ch chan triggerRecord
}

func (p *mockProvider) Trigger(ctx context.Context, gid string, cid, uid int64, event cluster.Event) error {
	p.ch <- triggerRecord{gid: gid, cid: cid, uid: uid, event: event}
	return nil
}

func (p *mockProvider) Deliver(ctx context.Context, gid, nid string, cid, uid int64, buf buffer.Buffer) error {
	buf.Release()
	return nil
}

func (p *mockProvider) GetState() (cluster.State, error) { return cluster.Work, nil }

func (p *mockProvider) SetState(state cluster.State) error { return nil }

// listenFreeAddr returns an idle local listen address.
func listenFreeAddr(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer listener.Close()

	return listener.Addr().String()
}

// newTestNodeLinker creates a NodeLinker for tests.
func newTestNodeLinker() *NodeLinker {
	return NewNodeLinker(context.Background(), &Options{
		ID:                  "test-gate",
		Kind:                cluster.Gate,
		Dispatch:            cluster.Random,
		ConnNum:             1,
		CallTimeout:         3 * time.Second,
		DialTimeout:         500 * time.Millisecond,
		DialRetryTimes:      1,
		FaultRecoveryTime:   5 * time.Second,
		CommandQueueSize:    128,
		CommandWriteTimeout: time.Second,
	})
}

func TestNodeLinkerTriggerNotFoundEvent(t *testing.T) {
	linker := newTestNodeLinker()
	defer linker.Close()

	err := linker.Trigger(context.Background(), &TriggerArgs{Event: cluster.Connect, CID: 100, UID: 200})
	if !errors.Is(err, errors.ErrNotFoundEvent) {
		t.Fatalf("expect ErrNotFoundEvent, got %v", err)
	}
}

func TestNodeLinkerTrigger(t *testing.T) {
	provider := &mockProvider{ch: make(chan triggerRecord, 1)}

	addr := listenFreeAddr(t)

	server, err := node.NewServer(provider, &node.ServerOptions{Addr: addr})
	if err != nil {
		t.Fatalf("create server failed: %v", err)
	}
	if err = server.Start(); err != nil {
		t.Fatalf("start server failed: %v", err)
	}
	defer server.Stop()

	linker := newTestNodeLinker()

	// Register a reachable node and an unreachable node at the same time: a failing trigger on
	// the unreachable node must neither block the caller nor affect event delivery to the
	// reachable node.
	defer linker.Close()
	linker.dispatcher.ReplaceServices(
		&registry.ServiceInstance{
			ID:       "test-node",
			Name:     cluster.Node.String(),
			Kind:     cluster.Node.String(),
			State:    cluster.Work.String(),
			Events:   []int{int(cluster.Connect)},
			Endpoint: "drpc://" + addr,
		},
		&registry.ServiceInstance{
			ID:       "dead-node",
			Name:     cluster.Node.String(),
			Kind:     cluster.Node.String(),
			State:    cluster.Work.String(),
			Events:   []int{int(cluster.Connect)},
			Endpoint: "drpc://127.0.0.1:1",
		},
	)

	start := time.Now()

	if err = linker.Trigger(context.Background(), &TriggerArgs{Event: cluster.Connect, CID: 100, UID: 200}); err != nil {
		t.Fatalf("trigger failed: %v", err)
	}

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("trigger should return promptly, took %v", elapsed)
	}

	select {
	case rec := <-provider.ch:
		if rec.gid != "test-gate" || rec.cid != 100 || rec.uid != 200 || rec.event != cluster.Connect {
			t.Fatalf("unexpected trigger record: %+v", rec)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("provider did not receive the event in time")
	}
}

type triggerCounter struct {
	mockProvider
	received atomic.Int64
}

func (p *triggerCounter) Trigger(context.Context, string, int64, int64, cluster.Event) error {
	p.received.Add(1)
	return nil
}

func newTriggerSubscribers(t testing.TB, n int) (*NodeLinker, []*triggerCounter) {
	t.Helper()
	var (
		l         = newTestNodeLinker()
		providers = make([]*triggerCounter, n)
		services  = make([]*registry.ServiceInstance, n)
	)
	for i := range n {
		providers[i] = &triggerCounter{}
		s, err := node.NewServer(providers[i], &node.ServerOptions{Addr: "127.0.0.1:0"})
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Stop() })
		services[i] = &registry.ServiceInstance{
			ID: strconv.Itoa(i), State: cluster.Work.String(), Events: []int{int(cluster.Disconnect)}, Endpoint: s.Endpoint().String(),
		}
	}
	t.Cleanup(func() { l.Close() })
	l.dispatcher.ReplaceServices(services...)
	for _, ep := range l.dispatcher.Endpoints() {
		if _, err := l.builder.Build(ep.Address()); err != nil {
			t.Fatal(err)
		}
	}
	return l, providers
}

func checkTriggerDeliveries(t testing.TB, l *NodeLinker, providers []*triggerCounter, want int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := l.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	for i, p := range providers {
		for p.received.Load() < want && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		if got := p.received.Load(); got != want {
			t.Fatalf("subscriber %d received %d events, want %d", i, got, want)
		}
	}
}

func TestTriggerMultipleSubscribers(t *testing.T) {
	l, providers := newTriggerSubscribers(t, 4)
	for i := range 32 {
		if err := l.Trigger(t.Context(), &TriggerArgs{Event: cluster.Disconnect, CID: int64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	checkTriggerDeliveries(t, l, providers, 32)
}

func BenchmarkNodeLinkerTrigger(b *testing.B) {
	for _, n := range []int{0, 1, 2, 4} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			l, providers := newTriggerSubscribers(b, n)
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				err := l.Trigger(ctx, &TriggerArgs{Event: cluster.Disconnect, CID: 1, UID: 42})
				if n != 0 && err != nil {
					b.Fatal(err)
				}
			}
			checkTriggerDeliveries(b, l, providers, int64(b.N))
		})
	}
}

func TestNodeLinkerClose(t *testing.T) {
	provider := &mockProvider{ch: make(chan triggerRecord, 1)}

	addr := listenFreeAddr(t)

	server, err := node.NewServer(provider, &node.ServerOptions{Addr: addr})
	if err != nil {
		t.Fatalf("create server failed: %v", err)
	}
	if err = server.Start(); err != nil {
		t.Fatalf("start server failed: %v", err)
	}
	defer server.Stop()

	linker := newTestNodeLinker()

	client, err := linker.builder.Build(addr)
	if err != nil {
		t.Fatalf("build client failed: %v", err)
	}

	if err = linker.Close(); err != nil {
		t.Fatalf("close linker failed: %v", err)
	}

	if err = client.Deliver(context.Background(), 1, 2, buffer.NewNocopyBuffer([]byte("after close"))); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("expect ErrClientClosed on delivery, got %v", err)
	}

	if _, err = linker.builder.Build(addr); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("expect ErrClientClosed on build, got %v", err)
	}

	if err = linker.Close(); err != nil {
		t.Fatalf("closing the linker twice failed: %v", err)
	}
}

func TestTriggerSingleSubscriber(t *testing.T) {
	var (
		provider = &mockProvider{ch: make(chan triggerRecord, 2)}
		addr     = listenFreeAddr(t)
		linker   = newTestNodeLinker()
		args     = &TriggerArgs{Event: cluster.Connect, CID: 7, UID: 9}
	)
	server, err := node.NewServer(provider, &node.ServerOptions{Addr: addr})
	if err != nil {
		t.Fatal(err)
	}
	if err = server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	defer linker.Close()
	linker.dispatcher.ReplaceServices(&registry.ServiceInstance{
		ID: "only", State: cluster.Work.String(), Events: []int{int(cluster.Connect)}, Endpoint: "drpc://" + addr,
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = linker.Trigger(ctx, args); err != nil {
		t.Fatal(err)
	}
	args.CID++
	if err = linker.Trigger(t.Context(), args); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-provider.ch:
		if r.cid != args.CID || r.uid != args.UID || r.event != args.Event || r.gid != "test-gate" {
			t.Fatal(r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing trigger")
	}
	if err = linker.Close(); err != nil {
		t.Fatal(err)
	}
	if err = linker.Trigger(t.Context(), args); err != nil {
		t.Fatalf("individual build failure returned: %v", err)
	}
}
