package gate

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	nodetransport "github.com/dobyte/due/v2/internal/transporter/node"
	"github.com/dobyte/due/v2/registry"
)

// stoppedBeforeDisconnectServer models a transport skipping an already closing connection.
type stoppedBeforeDisconnectServer struct {
	*gateServer
	stopped chan struct{}
}

func (s *stoppedBeforeDisconnectServer) Stop() error {
	close(s.stopped)
	return nil
}

type disconnectRecord struct {
	cid, uid int64
}

// disconnectNode records teardown notifications received over the actual internal link.
type disconnectNode struct {
	events chan disconnectRecord
}

func (p *disconnectNode) Trigger(_ context.Context, _ string, cid, uid int64, event cluster.Event) error {
	if event == cluster.Disconnect {
		p.events <- disconnectRecord{cid: cid, uid: uid}
	}
	return nil
}

func (*disconnectNode) Deliver(_ context.Context, _, _ string, _, _ int64, buf buffer.Buffer) error {
	buf.Release()
	return nil
}

func (*disconnectNode) GetState() (cluster.State, error) { return cluster.Work, nil }
func (*disconnectNode) SetState(cluster.State) error     { return nil }

type disconnectRegistry struct {
	*gateRegistry
	instance *registry.ServiceInstance
}

func (r *disconnectRegistry) Watch(context.Context, string) (registry.Watcher, error) {
	return &disconnectWatcher{instance: r.instance}, nil
}

type disconnectWatcher struct {
	instance *registry.ServiceInstance
}

func (w *disconnectWatcher) Next() ([]*registry.ServiceInstance, error) {
	if w.instance == nil {
		return nil, errors.ErrWatcherStopped
	}
	ins := w.instance
	w.instance = nil
	return []*registry.ServiceInstance{ins}, nil
}

func (*disconnectWatcher) Stop() error { return nil }

type shutdownRegistry struct {
	*gateRegistry
	stopped chan struct{}
	release chan struct{}
}

func (r *shutdownRegistry) Watch(context.Context, string) (registry.Watcher, error) {
	return r, nil
}

func (r *shutdownRegistry) Next() ([]*registry.ServiceInstance, error) {
	<-r.stopped
	return nil, errors.ErrWatcherStopped
}

func (r *shutdownRegistry) Stop() error {
	if r.release != nil {
		<-r.release
	}
	close(r.stopped)
	return nil
}

func TestGateDestroyReservesTimeForWrites(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newGateFixture(t)
		g := f.gate
		reg := &shutdownRegistry{gateRegistry: f.registry, stopped: make(chan struct{})}
		g.opts.registry = reg
		g.proxy = newProxy(g)
		g.proxy.nodeLinker.WatchClusterInstance()
		g.pending.Add(1)
		g.state.Store(int32(cluster.Hang))
		done := make(chan struct{})
		go func() { g.Destroy(); close(done) }()
		synctest.Wait()
		// A late disconnect plus a successful unbind exceeded the old timer.
		time.Sleep(3150 * time.Millisecond)
		synctest.Wait()
		select {
		case <-reg.stopped:
			t.Error("linker closed before disconnect cleanup")
		default:
		}
		g.pending.Add(-1)
		g.signalDrained()
		<-done
		<-reg.stopped
	})
}

func TestGateDestroyUsesRemainingBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newGateFixture(t).gate
		start := time.Now()
		g.SetDestroyDeadline(start.Add(2 * time.Second))
		g.pending.Add(1)
		g.state.Store(int32(cluster.Hang))
		go func() {
			<-g.cleanupCtx.Done()
			g.pending.Add(-1)
			g.signalDrained()
		}()
		g.Destroy()
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("cleanup used %s, expected one second reserved for writes and close", elapsed)
		}
	})
}

func TestGateDestroyBoundsMissingCallbackAndStalledWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			f   = newGateFixture(t)
			g   = f.gate
			reg = &shutdownRegistry{
				gateRegistry: f.registry,
				stopped:      make(chan struct{}),
				release:      make(chan struct{}),
			}
			closed = make(chan struct{})
			start  = time.Now()
		)
		defer close(reg.release)
		g.opts.registry = reg
		g.proxy = newProxy(g)
		g.proxy.nodeLinker.WatchClusterInstance()
		g.pending.Add(1)
		g.state.Store(int32(cluster.Work))
		go func() { g.Close(); close(closed) }()
		synctest.Wait()
		g.SetDestroyDeadline(start.Add(2 * time.Second))
		g.Destroy()
		<-closed
		if elapsed := time.Since(start); elapsed != 1900*time.Millisecond {
			t.Fatalf("stalled watch exceeded the shared deadline or returned early: %v", elapsed)
		}
		// A late callback following a forced close must remain safe.
		g.pending.Add(-1)
		g.signalDrained()
	})
}

func TestGateDestroyAfterNodeDrainFailure(t *testing.T) {
	var (
		f   = newGateFixture(t)
		g   = f.gate
		reg = &shutdownRegistry{gateRegistry: f.registry, stopped: make(chan struct{})}
	)
	defer g.cancel()
	g.opts.registry = reg
	g.proxy = newProxy(g)
	g.proxy.nodeLinker.WatchClusterInstance()
	// A second drain returns ErrClientClosed. Destroy must still close the
	// watcher, cancel the component and release shutdown waiters.
	if err := g.proxy.nodeLinker.Drain(t.Context()); err != nil {
		t.Fatal(err)
	}
	g.state.Store(int32(cluster.Hang))
	g.Destroy()
	if g.getState() != cluster.Shut || g.ctx.Err() == nil {
		t.Fatal("drain failure interrupted gate shutdown")
	}
	select {
	case <-reg.stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("node watcher was not stopped")
	}
}

func TestGateDestroyWaitsForDisconnectCleanup(t *testing.T) {
	recorder := &disconnectNode{events: make(chan disconnectRecord, 1)}
	server, err := nodetransport.NewServer(recorder, &nodetransport.ServerOptions{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })
	f := newGateFixture(t)
	g := f.gate
	t.Cleanup(g.cancel)
	g.opts.registry = &disconnectRegistry{gateRegistry: f.registry, instance: &registry.ServiceInstance{
		ID: "disconnect-node", Name: "node", Kind: "node", State: cluster.Work.String(),
		Endpoint: server.Endpoint().String(), Events: []int{int(cluster.Disconnect)},
	}}
	g.proxy = newProxy(g)
	g.proxy.nodeLinker.WatchClusterInstance()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for !g.proxy.nodeLinker.HasNode("disconnect-node") {
		select {
		case <-ctx.Done():
			t.Fatal("node was not discovered")
		case <-time.After(time.Millisecond):
		}
	}
	g.state.Store(int32(cluster.Work))
	conn := &securityConn{id: 1}
	g.handleConnect(conn)
	if err := g.session.bind(1, 100); err != nil {
		t.Fatal(err)
	}
	if err := f.locator.BindGate(ctx, 100, g.opts.id); err != nil {
		t.Fatal(err)
	}
	network := &stoppedBeforeDisconnectServer{gateServer: f.server, stopped: make(chan struct{})}
	g.opts.server = network
	allowDisconnect := make(chan struct{})
	var release sync.Once
	done := make(chan struct{})
	t.Cleanup(func() {
		release.Do(func() { close(allowDisconnect) })
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("Destroy did not finish after releasing disconnect")
		}
	})
	go func() {
		<-allowDisconnect
		g.handleDisconnect(conn)
	}()
	// Represents Close having entered Hang but exhausting its graceful shutdown budget.
	g.state.Store(int32(cluster.Hang))
	go func() { g.Destroy(); close(done) }()
	select {
	case <-network.stopped:
	case <-ctx.Done():
		t.Fatal("network did not stop")
	}
	if err := (&provider{gate: g}).Bind(ctx, 1, 200); !errors.Is(err, errors.ErrGateShutdown) {
		t.Fatalf("Destroy accepted a new binding: %v", err)
	}
	select {
	case <-done:
		t.Fatal("Destroy returned before the pending disconnect callback")
	case <-time.After(20 * time.Millisecond):
	}
	release.Do(func() { close(allowDisconnect) })
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("Destroy did not wait for cleanup to finish")
	}
	if gid, _ := f.locator.LocateGate(ctx, 100); gid != "" {
		t.Fatalf("Destroy left a stale location: %q", gid)
	}
	select {
	case event := <-recorder.events:
		if event.cid != 1 || event.uid != 100 {
			t.Fatalf("unexpected disconnect: %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("node did not receive Disconnect during Destroy")
	}
}

func TestGateDestroyClosesNodeClients(t *testing.T) {
	server, err := nodetransport.NewServer(
		&disconnectNode{events: make(chan disconnectRecord, 1)},
		&nodetransport.ServerOptions{Addr: "127.0.0.1:0"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err = server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Stop() })

	f := newGateFixture(t)
	g := f.gate
	t.Cleanup(g.cancel)
	g.opts.registry = &disconnectRegistry{gateRegistry: f.registry, instance: &registry.ServiceInstance{
		ID: "client-node", Name: "node", Kind: "node", State: cluster.Work.String(),
		Endpoint: server.Endpoint().String(),
	}}
	g.proxy = newProxy(g)
	g.proxy.nodeLinker.WatchClusterInstance()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	for !g.proxy.nodeLinker.HasNode("client-node") {
		select {
		case <-ctx.Done():
			t.Fatal("node was not discovered")
		case <-time.After(time.Millisecond):
		}
	}

	g.state.Store(int32(cluster.Work))

	// The request builds and caches a client to the node.
	if err = g.proxy.nodeLinker.SetState(ctx, "client-node", cluster.Busy); err != nil {
		t.Fatalf("set state failed: %v", err)
	}

	g.state.Store(int32(cluster.Hang))

	g.Destroy()

	if err = g.proxy.nodeLinker.SetState(ctx, "client-node", cluster.Busy); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("expect ErrClientClosed after destroy, got %v", err)
	}
}
