package grpc_test

import (
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	grpc "github.com/dobyte/due/transport/grpc/v2"
	"github.com/dobyte/due/transport/grpc/v2/internal/resolver/discovery"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	grpcapi "google.golang.org/grpc"
	"google.golang.org/grpc/attributes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/resolver/manual"
)

type healthDiscovery struct {
	*mockDiscovery
	addr string
}

func (d *healthDiscovery) Services(context.Context, string) ([]*registry.ServiceInstance, error) {
	d.services.Inc()
	return []*registry.ServiceInstance{{ID: "one", State: "work", Endpoint: "grpc://" + d.addr, Services: []string{"health"}}}, nil
}

func TestLateDiscoveryPreservesConnections(t *testing.T) {
	s, tr := healthServer(t, health.NewServer())
	target := "direct://" + s.Addr()
	direct := connection(t, tr, target)
	if err := checkHealth(t, direct); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.NewClient("discovery://health"); !errors.Is(err, errors.ErrMissingDiscovery) {
		t.Fatalf("missing discovery: %v", err)
	}
	d := &healthDiscovery{mockDiscovery: &mockDiscovery{watcher: newMockWatcher()}, addr: s.Addr()}
	tr.SetDefaultDiscovery(d)
	tr.SetDefaultDiscovery(&mockDiscovery{listErr: context.Canceled})
	for _, name := range []string{"discovery://health", "direct://one"} {
		if err := checkHealth(t, connection(t, tr, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if d.services.Load() != 1 || d.watches.Load() != 1 || direct != connection(t, tr, target) {
		t.Fatal("lost direct connection or initialized discovery twice")
	}
	if err := direct.Close(); err != nil {
		t.Fatal(err)
	}
	var (
		wg   sync.WaitGroup
		next [16]any
	)
	for i := range next {
		wg.Go(func() {
			c, err := tr.NewClient(target)
			if err != nil {
				t.Error(err)
				return
			}
			next[i] = c.Client()
		})
	}
	wg.Wait()
	for _, cc := range next {
		if cc == nil || cc == direct || cc != next[0] {
			t.Fatal("concurrent clients did not reuse a single replacement")
		}
	}
	if err := checkHealth(t, connection(t, tr, target)); err != nil {
		t.Fatal(err)
	}
	if err := connection(t, tr, target).Close(); err != nil {
		t.Fatal(err)
	}
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestNativeDiscoveryResolver(t *testing.T) {
	r := manual.NewBuilderWithScheme("discovery")
	tr := grpc.NewTransporter(grpc.WithClientDialOptions(grpcapi.WithResolvers(r)))
	defer tr.Close()
	connection(t, tr, "discovery://health")
}

func TestLateDiscoveryRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			tr = grpc.NewTransporter()
			d  = &mockDiscovery{listErr: context.DeadlineExceeded, watcher: newMockWatcher()}
		)
		defer tr.Close()
		direct := connection(t, tr, "direct://127.0.0.1:8000")
		tr.SetDefaultDiscovery(d)
		if _, err := tr.NewClient("discovery://assets"); err != context.DeadlineExceeded {
			t.Fatal(err)
		}
		if d.watcher.stopCalls.Load() != 1 {
			t.Fatal("failed query retained watcher")
		}
		d.listErr = nil
		d.watcher = newMockWatcher()
		if direct != connection(t, tr, "direct://127.0.0.1:8000") {
			t.Fatal("cooldown interrupted direct dial")
		}
		if _, err := tr.NewClient("direct://assets-id"); err != context.DeadlineExceeded {
			t.Fatalf("instance ID skipped discovery: %v", err)
		}
		time.Sleep(time.Second)
		checkConcurrentRetry(t, tr)
		if direct != connection(t, tr, "direct://127.0.0.1:8000") || d.services.Load() != 2 {
			t.Fatal("retry lost cached connection or reinitialized twice")
		}
	})
}

func TestConcurrentDefaultDiscovery(t *testing.T) {
	var (
		wg sync.WaitGroup
		tr = grpc.NewTransporter()
		d  = &mockDiscovery{watcher: newMockWatcher()}
	)
	defer tr.Close()
	for range 16 {
		wg.Go(func() { tr.SetDefaultDiscovery(d) })
		wg.Go(func() {
			if _, err := tr.NewClient("direct://127.0.0.1:8000"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	connection(t, tr, "discovery://health")
	if d.services.Load() != 1 || d.watches.Load() != 1 {
		t.Fatal("unexpected discovery attempts")
	}
}

// Fail the first replacement attempt, then install a fresh watcher.
type retryDiscovery struct {
	mockDiscovery
	replacement *mockWatcher
}

func (d *retryDiscovery) Watch(context.Context, string) (registry.Watcher, error) {
	switch d.watches.Inc() {
	case 1:
		return d.watcher, nil
	case 2:
		return nil, context.DeadlineExceeded
	default:
		return d.replacement, nil
	}
}

func TestWatcherRecoveryAndCancellation(t *testing.T) {
	for _, duringBackoff := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var (
				d  = &retryDiscovery{mockDiscovery: mockDiscovery{watcher: newMockWatcher()}, replacement: newMockWatcher()}
				tr = grpc.NewTransporter(grpc.WithClientDiscovery(d))
			)
			defer tr.Close()
			cc := connection(t, tr, "discovery://health")
			close(d.watcher.ch)
			synctest.Wait()
			time.Sleep(time.Second)
			synctest.Wait()
			if d.watches.Load() != 2 || d.watcher.stopCalls.Load() != 1 {
				t.Fatal("stopped watcher not retired and retried")
			}
			if !duringBackoff {
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if d.watches.Load() != 3 || d.services.Load() != 2 || cc != connection(t, tr, "discovery://health") {
					t.Fatal("failed to refresh discovery in place")
				}
			}
			if err := tr.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			if duringBackoff {
				if d.watches.Load() != 2 || d.replacement.stopCalls.Load() != 0 {
					t.Fatal("resubscribed after close")
				}
			} else if d.watches.Load() != 3 || d.replacement.stopCalls.Load() != 1 {
				t.Fatal("replacement watcher not closed exactly once")
			}
		})
	}
}

// Only changes occurring after subscription are signaled. The instance
// becomes available precisely when the watch is established.
type edgeDiscovery struct {
	*mockDiscovery
	addr string
}

func (d *edgeDiscovery) Services(context.Context, string) ([]*registry.ServiceInstance, error) {
	if d.watches.Load() == 0 {
		return nil, nil
	}
	return []*registry.ServiceInstance{{ID: "one", Endpoint: "grpc://" + d.addr, State: "work", Services: []string{"health"}}}, nil
}

func TestSubscriptionBeforeSnapshot(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	d := &edgeDiscovery{mockDiscovery: &mockDiscovery{watcher: newMockWatcher()}, addr: s.Addr()}
	tr := grpc.NewTransporter(grpc.WithClientDiscovery(d))
	defer tr.Close()
	if err := checkHealth(t, connection(t, tr, "discovery://health")); err != nil {
		t.Fatal(err)
	}
}

type failedQuery struct{ *stopDiscovery }

func (*failedQuery) Services(context.Context, string) ([]*registry.ServiceInstance, error) {
	return nil, context.DeadlineExceeded
}

func TestFailedQueryCleanupReentersClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := &failedQuery{stopDiscovery: &stopDiscovery{}}
		tr := grpc.NewTransporter(grpc.WithClientDiscovery(d))
		defer tr.Close()
		stopped := false
		d.stop = func() error {
			stopped = true
			if _, err := tr.NewClient("discovery://other"); err != context.DeadlineExceeded {
				t.Fatal(err)
			}
			return nil
		}
		if _, err := tr.NewClient("discovery://health"); err != context.DeadlineExceeded || !stopped {
			t.Fatalf("err=%v stopped=%t", err, stopped)
		}
	})
}

func TestTypedNilWatch(t *testing.T) {
	tr := grpc.NewTransporter(grpc.WithClientDiscovery(&mockDiscovery{}))
	defer tr.Close()
	if _, err := tr.NewClient("discovery://health"); !errors.Is(err, errors.ErrWatcherStopped) {
		t.Fatalf("invalid watcher: %v", err)
	}
}

func TestExplicitResolverPrecedence(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	for _, scheme := range []string{"discovery", "direct"} {
		r := manual.NewBuilderWithScheme(scheme)
		r.InitialState(resolver.State{Addresses: []resolver.Address{{Addr: s.Addr()}}})
		tr := grpc.NewTransporter(grpc.WithClientDiscovery(&mockDiscovery{watcher: newMockWatcher()}), grpc.WithClientDialOptions(grpcapi.WithResolvers(r), grpcapi.WithNoProxy()))
		err := checkHealth(t, connection(t, tr, scheme+"://health"))
		tr.Close()
		if err != nil {
			t.Fatalf("%s: %v", scheme, err)
		}
	}
}

func TestNativeEndpointFallback(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		if addr != s.Addr() {
			return nil, errors.ErrNotFoundEndpoint
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}
	for _, mode := range []grpc.Dispatch{grpc.Random, grpc.WeightedRoundRobin, grpc.ConsistentHash} {
		t.Run(string(mode), func(t *testing.T) {
			r := manual.NewBuilderWithScheme("manual")
			r.InitialState(resolver.State{Endpoints: []resolver.Endpoint{{Addresses: []resolver.Address{{Addr: "offline"}, {Addr: s.Addr()}}}}})
			tr := grpc.NewTransporter(grpc.WithClientDispatch(mode), grpc.WithClientDialOptions(grpcapi.WithResolvers(r), grpcapi.WithContextDialer(dial)))
			defer tr.Close()
			if err := checkHealth(t, connection(t, tr, "manual:///health")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDirectAddressDuringDiscoverySetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const addr = "direct://[::1]:8000"
		var (
			d      = &blockingDiscovery{mockDiscovery: mockDiscovery{watcher: newMockWatcher()}, entered: make(chan struct{})}
			tr     = grpc.NewTransporter()
			result = make(chan error, 1)
		)
		defer tr.Close()
		direct := connection(t, tr, addr)
		tr.SetDefaultDiscovery(d)
		go func() { _, err := tr.NewClient("discovery://health"); result <- err }()
		<-d.entered
		start := time.Now()
		if direct != connection(t, tr, addr) || time.Since(start) != 0 {
			t.Fatal("direct dial waited on discovery")
		}
		if err := tr.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-result; !errors.Is(err, errors.ErrClientClosed) {
			t.Fatalf("new client: %v", err)
		}
		if d.watcher.stopCalls.Load() != 1 {
			t.Fatal("late watcher not stopped exactly once")
		}
	})
}

type routingCredentials struct {
	credentials.TransportCredentials
	handshakes chan handshake
}

type handshake struct {
	raw   net.Conn
	route any
}

func (c *routingCredentials) Clone() credentials.TransportCredentials { return c }

func (c *routingCredentials) ClientHandshake(ctx context.Context, authority string, raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	select {
	case c.handshakes <- handshake{raw: raw, route: credentials.ClientHandshakeInfoFromContext(ctx).Attributes.Value("route")}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	return c.TransportCredentials.ClientHandshake(ctx, authority, raw)
}

func TestNativeEndpointUpdates(t *testing.T) {
	a, _ := healthServer(t, health.NewServer())
	b, _ := healthServer(t, health.NewServer())
	for _, mode := range []grpc.Dispatch{grpc.Random, grpc.WeightedRoundRobin, grpc.ConsistentHash} {
		t.Run(string(mode), func(t *testing.T) {
			var (
				r     = manual.NewBuilderWithScheme("manual")
				cred  = &routingCredentials{TransportCredentials: insecure.NewCredentials(), handshakes: make(chan handshake, 1)}
				tr    = grpc.NewTransporter(grpc.WithClientDispatch(mode), grpc.WithClientDialOptions(grpcapi.WithTransportCredentials(cred), grpcapi.WithResolvers(r), grpcapi.WithNoProxy()))
				state = func(first, second string, route int) resolver.State {
					attrs := attributes.New("route", route)
					return resolver.State{Endpoints: []resolver.Endpoint{{Addresses: []resolver.Address{{Addr: first, Attributes: attrs}, {Addr: second, Attributes: attrs}}}}}
				}
				expect = func(addr string, route int) net.Conn {
					t.Helper()
					select {
					case h := <-cred.handshakes:
						if h.raw.RemoteAddr().String() != addr || h.route != route {
							t.Fatalf("handshake at %s route %v, want %s route %d", h.raw.RemoteAddr(), h.route, addr, route)
						}
						return h.raw
					case <-time.After(3 * time.Second):
						t.Fatal("no handshake")
						return nil
					}
				}
			)
			defer tr.Close()
			r.InitialState(state(a.Addr(), b.Addr(), 1))
			cc := connection(t, tr, "manual:///health")
			if err := checkHealth(t, cc); err != nil {
				t.Fatal(err)
			}
			raw := expect(a.Addr(), 1)
			r.UpdateState(state(b.Addr(), a.Addr(), 1))
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}
			expect(b.Addr(), 1)
			if err := checkHealth(t, cc); err != nil {
				t.Fatal(err)
			}
			r.UpdateState(state(b.Addr(), a.Addr(), 2))
			expect(b.Addr(), 2)
			if err := checkHealth(t, cc); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWeightChangesReuseTransport(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	for _, mode := range []grpc.Dispatch{grpc.RoundRobin, grpc.WeightedRoundRobin} {
		t.Run(string(mode), func(t *testing.T) {
			var (
				r        = discovery.NewBuilder()
				observer = &rpcObserver{}
				tr       = grpc.NewTransporter(grpc.WithClientDispatch(mode), grpc.WithClientDialOptions(
					grpcapi.WithResolvers(r), grpcapi.WithNoProxy(), grpcapi.WithStatsHandler(observer),
				))
				cc = connection(t, tr, "discovery://health")
			)
			defer tr.Close()
			for weight := range 4 {
				r.UpdateStates([]*registry.ServiceInstance{{
					ID: "one", State: "work", Endpoint: "grpc://" + s.Addr(), Services: []string{"health"}, Weight: weight + 1,
				}})
				if err := checkHealth(t, cc); err != nil {
					t.Fatal(err)
				}
			}
			if got := observer.connections.Load(); got != 1 {
				t.Fatalf("got %d connections for weight-only changes", got)
			}
		})
	}
}
