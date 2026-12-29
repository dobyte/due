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
		// The second caller still waits for Shutdown, but a stalled Stop
		// must no longer hold the connection open.
		if err := <-second; err != nil || cc.GetState() != connectivity.Shutdown {
			t.Errorf("Close: %v, state=%v", err, cc.GetState())
		}
		select {
		case <-first:
			close(d.release)
			t.Fatal("initiator returned before watcher cleanup")
		default:
		}
		close(d.release)
		if err := <-first; err != nil {
			t.Fatal(err)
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
	for _, target := range []string{"direct://", "direct://:8000", "direct://host:bad", "direct://host:0", "direct://host:65536", "direct://[::1]:", "discovery://",
		"direct:127.0.0.1:9000", "direct:/127.0.0.1:9000", "discovery:health", "discovery:/health"} {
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

func TestDiscoveryPanicReleasesWaiters(t *testing.T) {
	for _, phase := range []string{"watch", "list"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					initErr     error
					attempts    int
					first       = newMockWatcher()
					replacement = newMockWatcher()
					entered     = make(chan struct{})
					release     = make(chan struct{})
					results     = make(chan error, 2)
					fail        = func() {
						close(entered)
						<-release
						panic("discovery failed")
					}
					d = &callbackDiscovery{
						watch: func(context.Context) (registry.Watcher, error) {
							attempts++
							if attempts > 1 {
								return replacement, nil
							}
							if phase == "watch" {
								fail()
							}
							return first, nil
						},
						list: func() ([]*registry.ServiceInstance, error) {
							if attempts == 1 {
								fail()
							}
							return nil, nil
						},
					}
					tr      = grpc.NewTransporter(grpc.WithClientDiscovery(d))
					request = func() {
						_, err := tr.NewClient("discovery://health")
						results <- err
					}
				)
				defer tr.Close()
				go request()
				<-entered
				go request()
				synctest.Wait()
				close(release)
				initErr = <-results
				if other := <-results; initErr == nil || other != initErr {
					t.Fatalf("initialization returned %v and %v", initErr, other)
				}
				if phase == "list" && first.stopCalls.Load() != 1 {
					t.Fatal("watcher leaked after query panic")
				}
				if _, again := tr.NewClient("discovery://health"); again != initErr || attempts != 1 {
					t.Fatalf("cooldown: %v, attempts=%d", again, attempts)
				}
				time.Sleep(time.Second)
				connection(t, tr, "discovery://health")
				if attempts != 2 {
					t.Fatalf("got %d attempts", attempts)
				}
			})
		})
	}
}

func TestResolverCloseReentersTransporter(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	var (
		channels  []*grpcapi.ClientConn
		a         = manual.NewBuilderWithScheme("alpha")
		b         = manual.NewBuilderWithScheme("beta")
		tr        = grpc.NewTransporter(grpc.WithClientDialOptions(grpcapi.WithResolvers(a, b), grpcapi.WithNoProxy()))
		done      = make(chan error, 1)
		callbacks = make(chan error, 2)
	)
	for _, r := range []*manual.Resolver{a, b} {
		r.CloseCallback = func() { callbacks <- tr.Close() }
		r.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: s.Addr()}}})
		cc := connection(t, tr, r.Scheme()+":///health")
		if err := checkHealth(t, cc); err != nil {
			t.Fatal(err)
		}
		channels = append(channels, cc)
	}
	go func() { done <- tr.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close blocked on native resolver")
	}
	for _, cc := range channels {
		select {
		case err := <-callbacks:
			if err != nil || cc.GetState() != connectivity.Shutdown {
				t.Fatalf("callback returned %v, state=%v", err, cc.GetState())
			}
		default:
			t.Fatal("Close returned before resolver cleanup")
		}
	}
}

func TestReconcileFailureReplacesWatcher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			subscriptions int
			queries       int
			first         = &queuedWatcher{mockWatcher: newMockWatcher(), events: [][]*registry.ServiceInstance{{{ID: "changed"}}}, drained: make(chan struct{})}
			replacement   = newMockWatcher()
			d             = &callbackDiscovery{
				watch: func(context.Context) (registry.Watcher, error) {
					subscriptions++
					if subscriptions == 1 {
						return first, nil
					}
					return replacement, nil
				},
				list: func() ([]*registry.ServiceInstance, error) {
					queries++
					if subscriptions == 1 && queries > 1 {
						return nil, context.DeadlineExceeded
					}
					return nil, nil
				},
			}
			tr = grpc.NewTransporter(grpc.WithClientDiscovery(d))
			cc = connection(t, tr, "discovery://health")
		)
		defer tr.Close()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if subscriptions != 2 || queries != 4 || first.stopCalls.Load() != 1 {
			t.Fatalf("subscriptions=%d queries=%d retired=%d", subscriptions, queries, first.stopCalls.Load())
		}
		if cc != connection(t, tr, "discovery://health") {
			t.Fatal("resubscription replaced client channel")
		}
		if err := tr.Close(); err != nil || replacement.stopCalls.Load() != 1 {
			t.Fatalf("close: %v, stops=%d", err, replacement.stopCalls.Load())
		}
	})
}

func TestIdleResolverInitiatesClose(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	var (
		r  = manual.NewBuilderWithScheme("idle")
		tr = grpc.NewTransporter(grpc.WithClientDialOptions(
			grpcapi.WithResolvers(r), grpcapi.WithNoProxy(), grpcapi.WithIdleTimeout(100*time.Millisecond),
		))
		done  = make(chan error, 1)
		other = connection(t, tr, "direct://"+s.Addr())
	)
	r.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: s.Addr()}}})
	r.CloseCallback = func() { done <- tr.Close() }
	cc := connection(t, tr, "idle:///health")
	if err := checkHealth(t, cc); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("close during idle transition: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("idle callback deadlocked")
	}
	if other.GetState() != connectivity.Shutdown {
		t.Fatal("idle resolver delayed another channel")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for state := cc.GetState(); state != connectivity.Shutdown; state = cc.GetState() {
		if !cc.WaitForStateChange(ctx, state) {
			t.Fatal("late native close did not finish")
		}
	}
}

func TestPartialWatchFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			attempts          int
			failed            = newMockWatcher()
			active            = newMockWatcher()
			failedReplacement = newMockWatcher()
			replacement       = newMockWatcher()
			d                 = &callbackDiscovery{
				watch: func(context.Context) (registry.Watcher, error) {
					attempts++
					switch attempts {
					case 1:
						return failed, context.DeadlineExceeded
					case 2:
						return active, nil
					case 3:
						return failedReplacement, context.DeadlineExceeded
					default:
						return replacement, nil
					}
				},
				list: func() ([]*registry.ServiceInstance, error) { return nil, nil },
			}
			tr = grpc.NewTransporter(grpc.WithClientDiscovery(d))
		)
		defer tr.Close()
		if _, err := tr.NewClient("discovery://health"); err != context.DeadlineExceeded || failed.stopCalls.Load() != 1 {
			t.Fatalf("startup error=%v stops=%d", err, failed.stopCalls.Load())
		}
		time.Sleep(time.Second)
		connection(t, tr, "discovery://health")
		close(active.ch)
		synctest.Wait()
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if attempts != 4 || failedReplacement.stopCalls.Load() != 1 || active.stopCalls.Load() != 1 {
			t.Fatalf("attempts=%d partial stops=%d active stops=%d", attempts, failedReplacement.stopCalls.Load(), active.stopCalls.Load())
		}
		if err := tr.Close(); err != nil || replacement.stopCalls.Load() != 1 {
			t.Fatalf("close=%v replacement stops=%d", err, replacement.stopCalls.Load())
		}
	})
}

func TestBlockedWatcherStopDoesNotDelayChannelShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			d       = &stopDiscovery{entered: make(chan struct{}), release: make(chan struct{})}
			tr      = grpc.NewTransporter(grpc.WithClientDiscovery(d))
			cc      = connection(t, tr, "direct://127.0.0.1:8011")
			started = make(chan struct{})
			result  = make(chan error, 1)
		)
		<-d.entered
		d.stop = func() error { close(started); <-d.release; return nil }
		defer close(d.release)
		start := time.Now()
		go func() { result <- tr.Close() }()
		<-started
		synctest.Wait()
		if cc.GetState() != connectivity.Shutdown {
			t.Fatal("blocked watcher held connection open")
		}
		if err := <-result; err != context.DeadlineExceeded || time.Since(start) != time.Second {
			t.Fatal(err, time.Since(start))
		}
	})
}
