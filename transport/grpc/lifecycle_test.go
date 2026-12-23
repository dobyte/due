package grpc_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	grpc "github.com/dobyte/due/transport/grpc/v2"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	grpcapi "google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"
)

type callbackDiscovery struct {
	watch func(context.Context) (registry.Watcher, error)
	list  func() ([]*registry.ServiceInstance, error)
}

func (d *callbackDiscovery) Watch(ctx context.Context, _ string) (registry.Watcher, error) {
	return d.watch(ctx)
}

func (d *callbackDiscovery) Services(context.Context, string) ([]*registry.ServiceInstance, error) {
	return d.list()
}

func TestCloseWhileLateDiscoveryUnwinds(t *testing.T) {
	s, tr := healthServer(t, health.NewServer())
	var (
		addr     = "direct://" + s.Addr()
		cc       = connection(t, tr, addr)
		entered  = make(chan struct{})
		release  = make(chan struct{})
		initDone = make(chan error, 1)
		closed   = make(chan error, 1)
		w        = newMockWatcher()
	)
	if err := checkHealth(t, cc); err != nil {
		t.Fatal(err)
	}
	tr.SetDefaultDiscovery(&callbackDiscovery{watch: func(ctx context.Context) (registry.Watcher, error) {
		close(entered)
		<-ctx.Done()
		<-release
		return w, nil
	}})
	go func() {
		_, err := tr.NewClient("discovery://health")
		initDone <- err
	}()
	<-entered
	go func() { closed <- tr.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("Close waited for Watch")
	}
	if err := tr.Close(); err != nil {
		t.Error(err)
	}
	for _, target := range []string{addr, "direct://127.0.0.1:8888", "discovery://health"} {
		if _, err := tr.NewClient(target); !errors.Is(err, errors.ErrClientClosed) {
			t.Errorf("%s: %v", target, err)
		}
	}
	if cc.GetState() != connectivity.Shutdown {
		t.Error("direct connection survived Close")
	}
	close(release)
	if err := <-initDone; !errors.Is(err, errors.ErrClientClosed) || w.stopCalls.Load() != 1 {
		t.Fatalf("late Watch: %v; stops=%d", err, w.stopCalls.Load())
	}
}

func TestInitializationReentry(t *testing.T) {
	for _, phase := range []string{"watch", "services"} {
		t.Run(phase, func(t *testing.T) {
			var (
				d       = &callbackDiscovery{}
				w       = newMockWatcher()
				tr      = grpc.NewTransporter(grpc.WithClientDiscovery(d))
				reenter = func() {
					tr.SetDefaultDiscovery(d)
					if _, err := tr.NewClient("discovery://other"); err == nil {
						t.Fatal("recursive client succeeded")
					}
					if err := tr.Close(); err != nil {
						t.Fatal(err)
					}
				}
			)
			d.watch = func(context.Context) (registry.Watcher, error) {
				if phase == "watch" {
					reenter()
				}
				return w, nil
			}
			d.list = func() ([]*registry.ServiceInstance, error) {
				if phase == "services" {
					reenter()
				}
				return nil, nil
			}
			if _, err := tr.NewClient("discovery://health"); !errors.Is(err, errors.ErrClientClosed) || w.stopCalls.Load() != 1 {
				t.Fatalf("client: %v; stops=%d", err, w.stopCalls.Load())
			}
		})
	}
}

func TestConcurrentCloseWaitsForConnectionCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			d        = &stopDiscovery{entered: make(chan struct{}), release: make(chan struct{})}
			tr       = grpc.NewTransporter(grpc.WithClientDiscovery(d))
			cc       = connection(t, tr, "direct://127.0.0.1:8011")
			stopping = make(chan struct{})
			first    = make(chan error, 1)
			second   = make(chan error, 1)
		)
		<-d.entered
		d.stop = func() error {
			close(stopping)
			<-d.release
			return tr.Close()
		}
		go func() { first <- tr.Close() }()
		<-stopping
		go func() { second <- tr.Close() }()
		synctest.Wait()
		select {
		case <-second:
			close(d.release)
			t.Fatal("second Close returned during cleanup")
		default:
		}
		close(d.release)
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if err := <-second; err != nil || cc.GetState() != connectivity.Shutdown {
			t.Fatalf("Close: %v, state=%v", err, cc.GetState())
		}
	})
}

func TestPendingInstanceRecoversWithoutNewClient(t *testing.T) {
	s, tr := healthServer(t, health.NewServer())
	var (
		cc = connection(t, tr, "direct://one")
		d  = &healthDiscovery{mockDiscovery: &mockDiscovery{watcher: newMockWatcher()}, addr: s.Addr()}
	)
	cc.Connect()
	tr.SetDefaultDiscovery(d)
	if err := checkHealth(t, cc); err != nil {
		t.Fatal(err)
	}
	if d.watches.Load() != 1 || d.services.Load() != 1 {
		t.Fatal("unexpected discovery count")
	}
}

func TestPendingInstanceBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			tr = grpc.NewTransporter()
			d  = &mockDiscovery{watchErr: context.DeadlineExceeded}
		)
		connection(t, tr, "direct://one")
		tr.SetDefaultDiscovery(d)
		synctest.Wait()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if d.watches.Load() != 3 {
			t.Fatalf("attempts: %d", d.watches.Load())
		}
		if err := tr.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if d.watches.Load() != 3 {
			t.Error("retry after close")
		}
	})
}

type queuedWatcher struct {
	*mockWatcher
	events  [][]*registry.ServiceInstance
	drained chan struct{}
}

func (w *queuedWatcher) Next() ([]*registry.ServiceInstance, error) {
	if len(w.events) == 0 {
		close(w.drained)
		return w.mockWatcher.Next()
	}
	event := w.events[0]
	w.events = w.events[1:]
	return event, nil
}

func TestReconcileFirstWatchEvents(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	for _, stale := range []bool{false, true} {
		var (
			calls  int
			latest = []*registry.ServiceInstance{{ID: "one", State: "work", Services: []string{"health"}, Endpoint: "grpc://" + s.Addr()}}
			w      = &queuedWatcher{mockWatcher: newMockWatcher(), drained: make(chan struct{})}
			d      = &callbackDiscovery{watch: func(context.Context) (registry.Watcher, error) { return w, nil }}
			tr     = grpc.NewTransporter(grpc.WithClientDiscovery(d))
		)
		if stale {
			w.events = [][]*registry.ServiceInstance{nil, {}}
		} else {
			w.events = [][]*registry.ServiceInstance{latest}
		}
		d.list = func() ([]*registry.ServiceInstance, error) {
			calls++
			if !stale && calls == 1 {
				return nil, nil
			}
			return latest, nil
		}
		cc := connection(t, tr, "discovery://health")
		<-w.drained
		if err := checkHealth(t, cc); err != nil {
			t.Errorf("stale=%t: %v", stale, err)
		}
		if err := tr.Close(); err != nil {
			t.Error(err)
		}
	}
}

func TestRejectMalformedDueTargets(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	var (
		tr     = grpc.NewTransporter()
		r      = manual.NewBuilderWithScheme("direct")
		native = grpc.NewTransporter(grpc.WithClientDialOptions(grpcapi.WithResolvers(r), grpcapi.WithNoProxy()))
	)
	defer native.Close()
	defer tr.Close()
	for _, target := range []string{"direct://", "direct://:8000", "direct://host:bad", "direct://host:0", "direct://host:65536", "direct://[::1]:", "discovery://"} {
		if _, err := tr.NewClient(target); !errors.Is(err, errors.ErrInvalidArgument) {
			t.Errorf("%s: %v", target, err)
		}
	}
	connection(t, tr, "direct://[::1]:65535")
	r.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: s.Addr()}}})
	if err := checkHealth(t, connection(t, native, "direct:///custom/path")); err != nil {
		t.Fatal(err)
	}
}

type revisionDiscovery struct {
	*mockWatcher
	instances []*registry.ServiceInstance
	revisions []uint64
	drained   chan struct{}
}

func (d *revisionDiscovery) Watch(context.Context, string) (registry.Watcher, error) { return d, nil }
func (d *revisionDiscovery) Services(context.Context, string) ([]*registry.ServiceInstance, error) {
	return nil, errors.ErrInvalidArgument
}
func (d *revisionDiscovery) ServicesWithRevision(context.Context, string) ([]*registry.ServiceInstance, uint64, error) {
	return nil, 10, nil
}
func (d *revisionDiscovery) NextWithRevision() ([]*registry.ServiceInstance, uint64, error) {
	if len(d.revisions) == 0 {
		close(d.drained)
		_, err := d.mockWatcher.Next()
		return nil, 0, err
	}
	rev := d.revisions[0]
	d.revisions = d.revisions[1:]
	if rev == 11 {
		return d.instances, rev, nil
	}
	return nil, rev, nil
}

func TestRevisionWatcherRejectsLateOlderEvent(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	var (
		d = &revisionDiscovery{
			mockWatcher: newMockWatcher(),
			instances:   []*registry.ServiceInstance{{ID: "one", Endpoint: "grpc://" + s.Addr(), State: "work", Services: []string{"health"}}},
			revisions:   []uint64{9, 10, 11, 10},
			drained:     make(chan struct{}),
		}
		tr = grpc.NewTransporter(grpc.WithClientDiscovery(d))
		cc = connection(t, tr, "discovery://health")
	)
	defer tr.Close()
	<-d.drained
	if err := checkHealth(t, cc); err != nil {
		t.Fatal(err)
	}
}
