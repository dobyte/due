package grpc_test

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	grpc "github.com/dobyte/due/transport/grpc/v2"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	grpcapi "google.golang.org/grpc"
	"google.golang.org/grpc/health"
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
		for range 2 {
			if _, err := tr.NewClient("discovery://assets"); err != context.DeadlineExceeded {
				t.Fatalf("retry: %v", err)
			}
			d.listErr = nil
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
				if d.watches.Load() != 3 || d.services.Load() != 3 || cc != connection(t, tr, "discovery://health") {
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
