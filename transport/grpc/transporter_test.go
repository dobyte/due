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
	"go.uber.org/atomic"
	grpcapi "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type mockWatcher struct {
	ch        chan struct{}
	stopCalls atomic.Int32
}

func newMockWatcher() *mockWatcher {
	return &mockWatcher{ch: make(chan struct{})}
}

func (w *mockWatcher) Next() ([]*registry.ServiceInstance, error) {
	<-w.ch
	return nil, errors.ErrWatcherStopped
}

func (w *mockWatcher) Stop() error {
	w.stopCalls.Add(1)
	select {
	case <-w.ch:
	default:
		close(w.ch)
	}
	return nil
}

type mockDiscovery struct {
	services atomic.Int32
	watches  atomic.Int32
	listErr  error
	watchErr error
	watcher  *mockWatcher
}

func (d *mockDiscovery) Watch(_ context.Context, _ string) (registry.Watcher, error) {
	d.watches.Inc()
	if d.watchErr != nil {
		return nil, d.watchErr
	}
	return d.watcher, nil
}

func (d *mockDiscovery) Services(_ context.Context, _ string) ([]*registry.ServiceInstance, error) {
	d.services.Inc()
	return nil, d.listErr
}

// TestTransporterClose verifies the end-to-end release path of Transporter.Close.
func TestTransporterClose(t *testing.T) {
	var (
		w  = newMockWatcher()
		tr = grpc.NewTransporter(grpc.WithClientDiscovery(&mockDiscovery{watcher: w}))
	)

	client, err := tr.NewClient("direct://127.0.0.1:8011")
	if err != nil {
		t.Fatalf("NewClient error: %v", err)
	}
	_ = client

	if err := tr.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}

	// The watcher is stopped through the full path.
	if n := w.stopCalls.Load(); n != 1 {
		t.Errorf("watcher.Stop should be called once, got %d", n)
	}

	// NewClient returns ErrClientClosed after Close.
	if _, err := tr.NewClient("direct://127.0.0.1:8011"); !errors.Is(err, errors.ErrClientClosed) {
		t.Errorf("NewClient after Close should return ErrClientClosed, got %v", err)
	}
}

func TestTransporterRetryDiscovery(t *testing.T) {
	tests := []struct {
		name      string
		listErr   error
		watchErr  error
		wantLists int32
	}{
		{name: "Services", listErr: context.DeadlineExceeded, wantLists: 2},
		{name: "Watch", watchErr: context.DeadlineExceeded, wantLists: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					d = &mockDiscovery{
						listErr:  tt.listErr,
						watchErr: tt.watchErr,
						watcher:  newMockWatcher(),
					}
					tr = grpc.NewTransporter(grpc.WithClientDiscovery(d))
				)
				defer tr.Close()
				if _, err := tr.NewClient("discovery://assets"); err != context.DeadlineExceeded {
					t.Fatalf("initial error = %v", err)
				}
				if tt.listErr != nil {
					if d.watcher.stopCalls.Load() != 1 {
						t.Fatal("failed list did not release the watch")
					}
					d.watcher = newMockWatcher()
				}
				d.listErr, d.watchErr = nil, nil
				if _, err := tr.NewClient("discovery://user"); err != context.DeadlineExceeded {
					t.Fatalf("error during cooldown = %v", err)
				}

				time.Sleep(time.Second)
				checkConcurrentRetry(t, tr)
				if _, err := tr.NewClient("discovery://user"); err != nil {
					t.Fatalf("second target after recovery: %v", err)
				}
				if d.services.Load() != tt.wantLists || d.watches.Load() != 2 {
					t.Fatalf("Services = %d, Watch = %d", d.services.Load(), d.watches.Load())
				}
				if err := tr.Close(); err != nil || d.watcher.stopCalls.Load() != 1 {
					t.Fatalf("Close = %v, Stop calls = %d", err, d.watcher.stopCalls.Load())
				}
			})
		})
	}
}

func checkConcurrentRetry(t *testing.T, tr *grpc.Transporter) {
	t.Helper()
	var (
		wg    sync.WaitGroup
		conns [32]any
	)
	for i := range conns {
		wg.Go(func() {
			c, err := tr.NewClient("discovery://assets")
			if err != nil {
				t.Errorf("retry: %v", err)
				return
			}
			conns[i] = c.Client()
		})
	}
	wg.Wait()
	for _, conn := range conns {
		if conn != conns[0] {
			t.Fatal("concurrent calls did not reuse the connection")
		}
	}
}

func TestTransporterRetryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			d  = &mockDiscovery{listErr: context.DeadlineExceeded, watcher: newMockWatcher()}
			tr = grpc.NewTransporter(grpc.WithClientDiscovery(d))
		)
		defer tr.Close()
		for i, seconds := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
			if _, err := tr.NewClient("discovery://assets"); err != d.listErr {
				t.Fatalf("attempt %d: %v", i+1, err)
			}
			d.watcher = newMockWatcher()
			time.Sleep(seconds*time.Second - time.Nanosecond)
			if _, err := tr.NewClient("discovery://user"); err != d.listErr {
				t.Fatalf("cooldown %d: %v", i+1, err)
			}
			if got := d.services.Load(); got != int32(i+1) {
				t.Fatalf("Services calls = %d, want %d", got, i+1)
			}
			time.Sleep(time.Nanosecond)
		}
		if err := tr.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		if _, err := tr.NewClient("discovery://user"); !errors.Is(err, errors.ErrClientClosed) {
			t.Fatalf("after Close: %v", err)
		}
	})
}

type blockingDiscovery struct {
	mockDiscovery
	entered chan struct{}
}

func (d *blockingDiscovery) Watch(ctx context.Context, _ string) (registry.Watcher, error) {
	close(d.entered)
	<-ctx.Done()
	// A registry can finish subscribing even after the caller has cancelled.
	return d.watcher, nil
}

func TestTransporterCloseDuringInitialization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			d = &blockingDiscovery{
				mockDiscovery: mockDiscovery{watcher: newMockWatcher()},
				entered:       make(chan struct{}),
			}
			tr     = grpc.NewTransporter(grpc.WithClientDiscovery(d))
			result = make(chan error, 1)
			start  = time.Now()
		)
		go func() {
			_, err := tr.NewClient("discovery://assets")
			result <- err
		}()
		<-d.entered
		if err := tr.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-result; !errors.Is(err, errors.ErrClientClosed) {
			t.Fatalf("initializing client after Close: %v", err)
		}
		if time.Since(start) != 0 || d.watcher.stopCalls.Load() != 1 {
			t.Fatalf("close took %v, Stop calls = %d", time.Since(start), d.watcher.stopCalls.Load())
		}
	})
}

func TestTransporterCloseBeforeFirstClient(t *testing.T) {
	var (
		d  = &mockDiscovery{listErr: context.DeadlineExceeded}
		tr = grpc.NewTransporter(grpc.WithClientDiscovery(d))
	)
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.NewClient("discovery://user"); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("after Close: %v", err)
	}
	if d.services.Load() != 0 {
		t.Fatal("called Services after Close")
	}
}

// stopDiscovery lets a test hold Next independently of the result of Stop.
type stopDiscovery struct {
	entered chan struct{}
	release chan struct{}
	stop    func() error
}

func (d *stopDiscovery) Services(context.Context, string) ([]*registry.ServiceInstance, error) {
	return nil, nil
}

func (d *stopDiscovery) Watch(context.Context, string) (registry.Watcher, error) {
	return d, nil
}

func (d *stopDiscovery) Next() ([]*registry.ServiceInstance, error) {
	close(d.entered)
	<-d.release
	return nil, errors.ErrWatcherStopped
}

func (d *stopDiscovery) Stop() error {
	return d.stop()
}

func TestTransporterStopReentersNewClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const target = "direct://127.0.0.1:8011"
		var (
			d  = &stopDiscovery{entered: make(chan struct{}), release: make(chan struct{})}
			tr = grpc.NewTransporter(grpc.WithClientDiscovery(d))
		)
		d.stop = func() error {
			close(d.release)
			if _, err := tr.NewClient(target); !errors.Is(err, errors.ErrClientClosed) {
				t.Errorf("NewClient in Stop: %v", err)
			}
			return nil
		}
		if _, err := tr.NewClient(target); err != nil {
			t.Fatal(err)
		}
		<-d.entered
		if err := tr.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestTransporterStopFailureDoesNotBlockClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const target = "direct://127.0.0.1:8011"
		var (
			d      = &stopDiscovery{entered: make(chan struct{}), release: make(chan struct{})}
			tr     = grpc.NewTransporter(grpc.WithClientDiscovery(d))
			result = make(chan error, 1)
		)
		d.stop = func() error { return context.Canceled }
		defer close(d.release)
		c, err := tr.NewClient(target)
		if err != nil {
			t.Fatal(err)
		}
		<-d.entered
		go func() { result <- tr.Close() }()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Close lost Stop error: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("Close blocked on Next after Stop failed")
		}
		if state := c.Client().(*grpcapi.ClientConn).GetState(); state != connectivity.Shutdown {
			t.Fatalf("connection state = %v, want Shutdown", state)
		}
		if _, err := tr.NewClient(target); !errors.Is(err, errors.ErrClientClosed) {
			t.Fatalf("NewClient after Close: %v", err)
		}
		if err := tr.Close(); err != nil {
			t.Fatalf("repeated Close: %v", err)
		}
	})
}

func TestTransporterStopWithoutUnblockingNext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			d     = &stopDiscovery{entered: make(chan struct{}), release: make(chan struct{})}
			tr    = grpc.NewTransporter(grpc.WithClientDiscovery(d))
			start = time.Now()
		)
		d.stop = func() error { return nil }
		defer close(d.release)
		if _, err := tr.NewClient("direct://127.0.0.1:8011"); err != nil {
			t.Fatal(err)
		}
		<-d.entered
		if err := tr.Close(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected a timeout waiting for Next, got %v", err)
		}
		if elapsed := time.Since(start); elapsed != time.Second {
			t.Fatalf("waited %v for Next, want 1s", elapsed)
		}
	})
}

func TestEmptyDiscoveryFailFast(t *testing.T) {
	for _, mode := range []grpc.Dispatch{grpc.Random, grpc.WeightedRoundRobin, grpc.ConsistentHash} {
		t.Run(string(mode), func(t *testing.T) {
			tr := grpc.NewTransporter(grpc.WithClientDiscovery(&mockDiscovery{watcher: newMockWatcher()}), grpc.WithClientDispatch(mode))
			defer tr.Close()
			c, err := tr.NewClient("discovery://missing")
			if err != nil {
				t.Fatal(err)
			}
			invoke := func(wait bool, timeout time.Duration) codes.Code {
				ctx, cancel := context.WithTimeout(t.Context(), timeout)
				defer cancel()
				return status.Code(c.Call(ctx, "Assets", "Read", &emptypb.Empty{}, &emptypb.Empty{}, grpcapi.WaitForReady(wait)))
			}
			if got := invoke(false, 2*time.Second); got != codes.Unavailable {
				t.Fatalf("fail-fast: %v", got)
			}
			if got := invoke(true, 30*time.Millisecond); got != codes.DeadlineExceeded {
				t.Fatalf("wait for ready: %v", got)
			}
		})
	}
}
