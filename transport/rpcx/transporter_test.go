package rpcx_test

import (
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	rpcx "github.com/dobyte/due/transport/rpcx/v2"
	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
	"go.uber.org/atomic"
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
	if d.listErr != nil {
		return nil, d.listErr
	}
	return []*registry.ServiceInstance{{
		ID:       "local",
		State:    cluster.Work.String(),
		Endpoint: "rpcx://127.0.0.1:8011",
		Services: []string{"assets", "user"},
	}}, nil
}

// TestTransporterClose verifies the end-to-end release path of Transporter.Close.
func TestTransporterClose(t *testing.T) {
	var (
		w  = newMockWatcher()
		tr = rpcx.NewTransporter(rpcx.WithClientDiscovery(&mockDiscovery{watcher: w}))
	)

	c, err := tr.NewClient("discovery://assets")
	if err != nil {
		t.Fatalf("NewClient error: %v", err)
	}

	if err := tr.Close(); err != nil {
		t.Fatalf("Close error: %v", err)
	}

	// The watcher is stopped through the full path.
	if n := w.stopCalls.Load(); n != 1 {
		t.Errorf("watcher.Stop should be called once, got %d", n)
	}
	if err := c.Call(t.Context(), "assets", "Get", 1, new(int)); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("first call on retained client: %v", err)
	}

	// NewClient returns ErrClientClosed after Close.
	if _, err := tr.NewClient("direct://127.0.0.1:8011"); !errors.Is(err, errors.ErrClientClosed) {
		t.Errorf("NewClient after Close should return ErrClientClosed, got %v", err)
	}
}

func TestExistingClientAfterClose(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	tr := rpcx.NewTransporter(rpcx.WithClientFailMode(cli.Failfast))
	defer tr.Close()
	c, err := tr.NewClient("direct://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	native, ok := c.Client().(*cli.OneClient)
	if !ok {
		t.Fatal("expected native OneClient")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.Call(ctx, "assets", "Get", 1, new(int)) }()
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight call returned %v", err)
	}
	for _, service := range []string{"assets", "user"} {
		if err := c.Call(ctx, service, "Get", 1, new(int)); !errors.Is(err, errors.ErrClientClosed) {
			t.Fatalf("Call(%s) after close: %v", service, err)
		}
	}
	if err := native.Call(ctx, "user", "Get", 1, new(int)); !errors.Is(err, cli.ErrXClientNoServer) {
		t.Fatalf("native lazy client received a server after close: %v", err)
	}
	if err := listener.SetDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if extra, err := listener.Accept(); err == nil {
		extra.Close()
		t.Fatal("dialed a new connection after close")
	} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
}

func TestTransporterRetryDiscovery(t *testing.T) {
	tests := []struct {
		name         string
		listErr      error
		watchErr     error
		wantServices int32
		wantStops    int32
	}{
		{name: "Services", listErr: context.DeadlineExceeded, wantServices: 2, wantStops: 1},
		{name: "Watch", watchErr: context.DeadlineExceeded, wantServices: 1},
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
					tr = rpcx.NewTransporter(rpcx.WithClientDiscovery(d), rpcx.WithClientPoolSize(1))
				)
				defer tr.Close()
				if _, err := tr.NewClient("discovery://assets"); err != context.DeadlineExceeded {
					t.Fatalf("initial error = %v", err)
				}
				if got := d.watcher.stopCalls.Load(); got != tt.wantStops {
					t.Fatalf("Stop calls after failure = %d, want %d", got, tt.wantStops)
				}
				d.watcher = newMockWatcher()
				d.listErr, d.watchErr = nil, nil
				if _, err := tr.NewClient("discovery://user"); err != context.DeadlineExceeded {
					t.Fatalf("error during cooldown = %v", err)
				}

				time.Sleep(time.Second)
				checkConcurrentRetry(t, tr)
				if _, err := tr.NewClient("discovery://user"); err != nil {
					t.Fatalf("second target after recovery: %v", err)
				}
				if d.services.Load() != tt.wantServices || d.watches.Load() != 2 {
					t.Fatalf("Services = %d, Watch = %d", d.services.Load(), d.watches.Load())
				}
				if err := tr.Close(); err != nil || d.watcher.stopCalls.Load() != 1 {
					t.Fatalf("Close = %v, Stop calls = %d", err, d.watcher.stopCalls.Load())
				}
			})
		})
	}
}

func checkConcurrentRetry(t *testing.T, tr *rpcx.Transporter) {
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
			t.Fatal("concurrent calls did not reuse the single-client pool")
		}
	}
}

func TestTransporterRetryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			d  = &mockDiscovery{watchErr: context.DeadlineExceeded}
			tr = rpcx.NewTransporter(rpcx.WithClientDiscovery(d))
		)
		defer tr.Close()
		for i, seconds := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
			if _, err := tr.NewClient("discovery://assets"); err != d.watchErr {
				t.Fatalf("attempt %d: %v", i+1, err)
			}
			time.Sleep(seconds*time.Second - time.Nanosecond)
			if _, err := tr.NewClient("discovery://user"); err != d.watchErr {
				t.Fatalf("cooldown %d: %v", i+1, err)
			}
			if got := d.watches.Load(); got != int32(i+1) {
				t.Fatalf("Watch calls = %d, want %d", got, i+1)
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
			tr     = rpcx.NewTransporter(rpcx.WithClientDiscovery(d))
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
		d  = &mockDiscovery{watchErr: context.DeadlineExceeded}
		tr = rpcx.NewTransporter(rpcx.WithClientDiscovery(d))
	)
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.NewClient("discovery://user"); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("after Close: %v", err)
	}
	if d.watches.Load() != 0 {
		t.Fatal("called Watch after Close")
	}
}

// stopDiscovery lets a test hold Next independently of the result of Stop.
type stopDiscovery struct {
	entered chan struct{}
	release chan struct{}
	stop    func() error
	listErr error
}

func (d *stopDiscovery) Services(context.Context, string) ([]*registry.ServiceInstance, error) {
	return nil, d.listErr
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

func TestTransporterStopReentersFailedInitialization(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			d  = &stopDiscovery{listErr: context.DeadlineExceeded}
			tr = rpcx.NewTransporter(rpcx.WithClientDiscovery(d))
		)
		defer tr.Close()
		d.stop = func() error {
			if _, err := tr.NewClient("discovery://user"); !errors.Is(err, d.listErr) {
				t.Errorf("callback did not observe cooldown: %v", err)
			}
			return context.Canceled
		}
		_, err := tr.NewClient("discovery://assets")
		if !errors.Is(err, d.listErr) || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected both query and rollback errors, got %v", err)
		}
	})
}

func TestTransporterStopReentersNewClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const target = "direct://127.0.0.1:8011"
		var (
			d  = &stopDiscovery{entered: make(chan struct{}), release: make(chan struct{})}
			tr = rpcx.NewTransporter(rpcx.WithClientDiscovery(d))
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
			tr     = rpcx.NewTransporter(rpcx.WithClientDiscovery(d))
			result = make(chan error, 1)
		)
		d.stop = func() error { return context.Canceled }
		defer close(d.release)
		_, err := tr.NewClient(target)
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
			tr    = rpcx.NewTransporter(rpcx.WithClientDiscovery(d))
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

func TestTransporterConcurrentPoolClose(t *testing.T) {
	const target = "direct://127.0.0.1:8011"
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		tr    = rpcx.NewTransporter()
	)
	if _, err := tr.NewClient(target); err != nil {
		t.Fatal(err)
	}
	for range 32 {
		wg.Go(func() {
			<-start
			for range 100 {
				if _, err := tr.NewClient(target); err != nil {
					if !errors.Is(err, errors.ErrClientClosed) {
						t.Errorf("NewClient during Close: %v", err)
					}
					return
				}
			}
		})
	}
	close(start)
	if err := tr.Close(); err != nil {
		t.Error(err)
	}
	wg.Wait()
	if _, err := tr.NewClient(target); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("after Close: %v", err)
	}
}

func TestCanceledCallDoesNotAffectOtherRequests(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	tr := rpcx.NewTransporter(rpcx.WithClientPoolSize(1))
	defer tr.Close()
	client, err := tr.NewClient("direct://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first := make(chan error, 1)
	go func() { first <- client.Call(ctx, "Assets", "Read", 1, new(int)) }()
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	read := func(method string) *protocol.Message {
		req := protocol.NewMessage()
		if err := req.Decode(conn); err != nil {
			t.Fatal(err)
		}
		if req.ServiceMethod != method {
			t.Fatalf("received %s, want %s", req.ServiceMethod, method)
		}
		for key := range req.Metadata {
			if key != share.ServerTimeout && key != "trace" {
				t.Fatalf("unexpected wire metadata %q", key)
			}
		}
		return req
	}
	req := read("Read")
	expired, stop := context.WithCancel(ctx)
	stop()
	if err := client.Call(expired, "Assets", "Grant", 2, new(int)); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled call: %v", err)
	}
	// The next frame must be the admitted request, never Grant.
	active, abort := context.WithCancel(context.WithValue(ctx, share.ReqMetaDataKey, map[string]string{"trace": "ok"}))
	defer abort()
	second := make(chan error, 1)
	go func() { second <- client.Call(active, "Assets", "Check", 3, new(int)) }()
	if next := read("Check"); next.Seq() != req.Seq()+1 || next.Metadata["trace"] != "ok" {
		t.Fatalf("unexpected request: %v", next)
	}
	abort()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Fatalf("in-flight cancellation: %v", err)
	}
	req.SetMessageType(protocol.Response)
	if _, err := req.WriteTo(conn); err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Fatalf("independent call failed: %v", err)
	}
}
