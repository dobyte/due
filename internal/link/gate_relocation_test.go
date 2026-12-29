package link

import (
	"bytes"
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/locate"
)

func TestGatePushAfterEndpointRemoval(t *testing.T) {
	for _, ack := range []bool{false, true} {
		t.Run(fmt.Sprintf("ack=%t", ack), func(t *testing.T) {
			var (
				calls    int
				opts     = baseLinkOptions()
				received = make(chan []byte, 2)
				provider = &gateProviderStub{pushFn: func(_ context.Context, _ cluster.Session, _ int64, _ bool, buf buffer.Buffer) error {
					received <- bytes.Clone(buf.Bytes())
					return nil
				}}
			)
			_, addr := startGateServer(t, provider)
			opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
				calls++
				return "new", nil
			}}
			linker := NewGateLinker(t.Context(), opts)
			defer linker.Close()
			linker.dispatcher.ReplaceServices(gateService("new", addr))
			linker.sources.Store(int64(1), "old")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for range 2 {
				if err := linker.Push(ctx, &PushArgs{
					Kind: cluster.User, Target: 1, Ack: ack,
					Message: &Message{Route: 59, Data: []byte("payload")},
				}); err != nil {
					t.Fatal(err)
				}
				select {
				case data := <-received:
					if !bytes.HasSuffix(data, []byte("payload")) {
						t.Fatalf("damaged push: %x", data)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if calls != 1 || provider.pushCount.Load() != 2 {
				t.Fatalf("lookups=%d pushes=%d", calls, provider.pushCount.Load())
			}
			if gid, _ := linker.sources.Load(int64(1)); gid != "new" {
				t.Fatalf("cached gate = %v", gid)
			}
		})
	}
}

func TestGateMissingEndpointRetryLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		gid       string
		lookupErr error
		want      error
	}{
		{"same gate", "old", nil, errors.ErrNotFoundEndpoint},
		{"another missing gate", "missing", nil, errors.ErrNotFoundEndpoint},
		{"offline", "", nil, errors.ErrNotFoundUserLocation},
		{"locator failure", "", context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				calls int
				opts  = baseLinkOptions()
			)
			opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
				calls++
				return tc.gid, tc.lookupErr
			}}
			linker := NewGateLinker(t.Context(), opts)
			defer linker.Close()
			for _, ack := range []bool{false, true} {
				calls = 0
				linker.sources.Store(int64(1), "old")
				payload := buffer.NewBytes([]byte("payload"))
				if ack {
					payload.Delay(2)
				}
				if err := linker.doPush(t.Context(), cluster.User, 1, false, payload, ack); !errors.Is(err, tc.want) {
					t.Fatalf("ack=%t error=%v want=%v", ack, err, tc.want)
				}
				if gid, ok := linker.sources.Load(int64(1)); ok || calls != 1 || payload.Len() != 0 {
					t.Fatalf("ack=%t cached=%v lookups=%d bytes=%d", ack, gid, calls, payload.Len())
				}
			}
		})
	}
}

func TestGateRebindDuringRelocation(t *testing.T) {
	var (
		linker   *GateLinker
		opts     = baseLinkOptions()
		provider = &gateProviderStub{}
	)
	_, addr := startGateServer(t, provider)
	opts.Locator = &locatorStub{locateGateFn: func(_ context.Context, uid int64) (string, error) {
		// A bind notification arrived while the old lookup was in flight.
		linker.sources.Store(uid, "new")
		return "old", nil
	}}
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.dispatcher.ReplaceServices(gateService("new", addr))
	linker.sources.Store(int64(1), "old")
	if ip, err := linker.GetIP(t.Context(), &GetIPArgs{Kind: cluster.User, Target: 1}); err != nil || ip != "127.0.0.1" {
		t.Fatalf("GetIP = %q, %v", ip, err)
	}
	if gid, _ := linker.sources.Load(int64(1)); gid != "new" {
		t.Fatalf("cached gate = %v", gid)
	}
}

func TestIndirectGetIPAfterSessionMiss(t *testing.T) {
	var (
		linker  *GateLinker
		opts    = baseLinkOptions()
		oldGate = &gateProviderStub{getIPFn: func(context.Context, cluster.Session, int64) (string, error) {
			return "", errors.ErrNotFoundSession
		}}
		newGate = &gateProviderStub{getIPFn: func(context.Context, cluster.Session, int64) (string, error) {
			return "2001:db8::1", nil
		}}
	)
	_, oldAddr := startGateServer(t, oldGate)
	_, newAddr := startGateServer(t, newGate)
	opts.Locator = &locatorStub{locateGateFn: func(_ context.Context, uid int64) (string, error) {
		if uid == 1 {
			return "new", nil
		}
		return "old", nil
	}}
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.dispatcher.ReplaceServices(gateService("old", oldAddr), gateService("new", newAddr))
	for _, tc := range []struct {
		uid  int64
		want string
	}{{1, "2001:db8::1"}, {2, ""}} {
		linker.sources.Store(tc.uid, "old")
		ip, err := linker.GetIP(t.Context(), &GetIPArgs{Kind: cluster.User, Target: tc.uid})
		if err != nil || ip != tc.want {
			t.Fatalf("uid %d: got %q, %v, want %q", tc.uid, ip, err, tc.want)
		}
	}
	if oldGate.getIPCount.Load() != 2 || newGate.getIPCount.Load() != 1 {
		t.Fatalf("unexpected calls to old/new gates: %d/%d", oldGate.getIPCount.Load(), newGate.getIPCount.Load())
	}
}

func TestIndirectSubscriptionCancelsSiblingLookup(t *testing.T) {
	var (
		linker  *GateLinker
		opts    = baseLinkOptions()
		started = make(chan struct{})
		args    = &SubscribeArgs{Kind: cluster.User, Targets: []int64{1, 2}, Channel: "room"}
	)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	opts.Locator = &locatorStub{locateGateFn: func(c context.Context, uid int64) (string, error) {
		if uid == 1 {
			select {
			case <-started:
				return "", errors.ErrNotFoundUserLocation
			case <-c.Done():
				return "", c.Err()
			}
		}
		close(started)
		<-c.Done()
		return "", c.Err()
	}}
	linker = NewGateLinker(ctx, opts)
	defer linker.Close()
	if err := linker.Subscribe(ctx, args); !errors.Is(err, errors.ErrNotFoundUserLocation) || ctx.Err() != nil {
		t.Fatalf("first error = %v, caller context = %v", err, ctx.Err())
	}
}

func TestGatePushRelocationBoundaries(t *testing.T) {
	var (
		calls    int
		opts     = baseLinkOptions()
		provider = &gateProviderStub{pushFn: func(_ context.Context, _ cluster.Session, uid int64, _ bool, _ buffer.Buffer) error {
			if uid == 1 {
				return errors.ErrNotFoundSession
			}
			return errors.ErrUnknownError
		}}
	)
	_, addr := startGateServer(t, provider)
	opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
		calls++
		return "new", nil
	}}
	linker := NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.dispatcher.ReplaceServices(gateService("new", addr))
	for _, tc := range []struct {
		name     string
		uid      int64
		cached   string
		explicit string
		wantErr  error
		lookups  int
		pushes   int64
	}{
		{"missing endpoint then missing session", 1, "old", "", errors.ErrNotFoundSession, 1, 1},
		{"unknown result", 2, "new", "", errors.ErrUnknownError, 0, 1},
		{"explicit gate", 3, "new", "old", errors.ErrNotFoundEndpoint, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			before := provider.pushCount.Load()
			linker.sources.Store(tc.uid, tc.cached)
			if err := linker.Push(t.Context(), &PushArgs{
				Kind: cluster.User, Target: tc.uid, GID: tc.explicit, Ack: true,
				Message: &Message{Route: 59, Data: []byte("payload")},
			}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Push error = %v, want %v", err, tc.wantErr)
			}
			if pushes := provider.pushCount.Load() - before; pushes != tc.pushes || calls != tc.lookups {
				t.Fatalf("lookups=%d pushes=%d", calls, pushes)
			}
		})
	}
}

func TestGateLookupInvalidatedWhileInFlight(t *testing.T) {
	var (
		opts    = baseLinkOptions()
		watcher = &locateWatcherStub{steps: make(chan locateWatchStep)}
		lookups int
	)
	defer watcher.Stop()
	notify := func(events ...*locate.Event) {
		watcher.steps <- locateWatchStep{events: events}
		watcher.steps <- locateWatchStep{} // Wait until the previous batch was applied.
	}
	opts.Locator = &locatorStub{
		watchFn: func(context.Context, ...string) (locate.Watcher, error) { return watcher, nil },
		locateGateFn: func(_ context.Context, uid int64) (string, error) {
			lookups++
			if lookups > 1 {
				return "", nil
			}
			notify(&locate.Event{UID: uid, InsID: "old", Type: locate.UnbindGate})
			return "old", nil
		},
	}
	linker := NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.WatchUserLocate()
	for range 2 {
		if gid, err := linker.LocateGate(t.Context(), 7); gid != "" || !errors.Is(err, errors.ErrNotFoundUserLocation) {
			t.Fatalf("stale lookup: %q, %v", gid, err)
		}
	}
	notify(&locate.Event{UID: 7, InsID: "new", Type: locate.BindGate}, &locate.Event{UID: 7, InsID: "old", Type: locate.UnbindGate})
	if gid, err := linker.LocateGate(t.Context(), 7); gid != "new" || err != nil || lookups != 2 {
		t.Fatalf("lost rebind: %q, %v, lookups %d", gid, err, lookups)
	}
}

func TestGateUnbindPreservesConcurrentRebind(t *testing.T) {
	var (
		linker *GateLinker
		opts   = baseLinkOptions()
	)
	opts.Locator = &locatorStub{}
	_, addr := startGateServer(t, &gateProviderStub{unbindFn: func(_ context.Context, uid int64) error {
		linker.sources.Store(uid, "new")
		return nil
	}})
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.dispatcher.ReplaceServices(gateService("old", addr))
	linker.sources.Store(int64(1), "old")
	if err := linker.UnbindGate(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
	if got, _ := linker.sources.Load(int64(1)); got != "new" {
		t.Fatalf("lost new binding: %v", got)
	}
}

func TestRebindWakesGateLookupWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			opts   = baseLinkOptions()
			resume = make(chan struct{})
			first  = make(chan string, 1)
			second = make(chan string, 1)
		)
		opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
			<-resume
			return "old", nil
		}}
		linker := NewGateLinker(t.Context(), opts)
		defer linker.Close()
		lookup := func(out chan<- string) {
			gid, err := linker.LocateGate(t.Context(), 7)
			if err != nil {
				t.Error(err)
			}
			out <- gid
		}
		go lookup(first)
		synctest.Wait()
		go lookup(second)
		synctest.Wait()
		linker.rememberGate(7, "new")
		synctest.Wait()
		select {
		case gid := <-second:
			if gid != "new" {
				t.Errorf("waiter got %q", gid)
			}
		default:
			t.Error("waiter blocked on obsolete lookup")
		}
		close(resume)
		if gid := <-first; gid != "new" {
			t.Fatalf("stale result: %q", gid)
		}
	})
}

func TestGateBindResponseAfterRebind(t *testing.T) {
	var (
		linker  *GateLinker
		opts    = baseLinkOptions()
		watcher = &locateWatcherStub{steps: make(chan locateWatchStep)}
	)
	opts.Locator = &locatorStub{
		watchFn: func(context.Context, ...string) (locate.Watcher, error) { return watcher, nil },
	}
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.WatchUserLocate()
	_, addr := startGateServer(t, &gateProviderStub{bindFn: func(_ context.Context, cid, uid int64) error {
		watcher.steps <- locateWatchStep{events: []*locate.Event{
			{UID: uid, InsID: "old", Type: locate.BindGate},
			{UID: uid, InsID: "new", Type: locate.BindGate},
		}}
		watcher.steps <- locateWatchStep{}
		return nil
	}})
	linker.dispatcher.ReplaceServices(gateService("old", addr))
	if err := linker.BindGate(t.Context(), "old", 1, 7); err != nil {
		t.Fatal(err)
	}
	if got, _ := linker.sources.Load(int64(7)); got != "new" || len(linker.binding) != 0 {
		t.Fatalf("late response replaced new binding: %v", got)
	}
}

func TestGateConcurrentMissesShareFailure(t *testing.T) {
	for _, failure := range []error{nil, errors.ErrUnknownError} {
		synctest.Test(t, func(t *testing.T) {
			var (
				linker *GateLinker
				calls  atomic.Int32
				opts   = baseLinkOptions()
				done   = make(chan error, 20)
				want   = failure
			)
			if failure == nil {
				want = errors.ErrNotFoundUserLocation
			}
			opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
				calls.Add(1)
				time.Sleep(100 * time.Millisecond)
				return "", failure
			}}
			linker = NewGateLinker(t.Context(), opts)
			defer linker.Close()
			for range cap(done) {
				go func() {
					_, err := linker.LocateGate(t.Context(), 7)
					done <- err
				}()
			}
			for range cap(done) {
				if err := <-done; !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("concurrent misses required %d queries", calls.Load())
			}
			if _, err := linker.LocateGate(t.Context(), 7); !errors.Is(err, want) || calls.Load() != 2 {
				t.Fatal("negative lookup result was cached")
			}
		})
	}
}

func TestGateLookupLeaderCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			linker *GateLinker
			opts   = baseLinkOptions()
			leader = make(chan error, 1)
			waiter = make(chan string, 1)
		)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts.Locator = &locatorStub{locateGateFn: func(c context.Context, uid int64) (string, error) {
			if c == ctx {
				<-c.Done()
				return "", c.Err()
			}
			return "live", nil
		}}
		linker = NewGateLinker(t.Context(), opts)
		defer linker.Close()
		go func() {
			_, err := linker.LocateGate(ctx, 7)
			leader <- err
		}()
		synctest.Wait()
		go func() {
			gid, _ := linker.LocateGate(t.Context(), 7)
			waiter <- gid
		}()
		synctest.Wait()
		cancel()
		if !errors.Is(<-leader, context.Canceled) || <-waiter != "live" {
			t.Fatal("leader cancellation affected another caller")
		}
	})
}

func TestGateLookupDuringMigration(t *testing.T) {
	for _, miss := range []bool{false, true} {
		var (
			linker *GateLinker
			opts   = baseLinkOptions()
			reads  int
		)
		opts.Locator = &locatorStub{locateGateFn: func(_ context.Context, uid int64) (string, error) {
			reads++
			if miss {
				linker.rememberGate(uid, "new")
				return "", errors.ErrNotFoundUserLocation
			}
			linker.forgetGate(uid, "old")
			linker.forgetGate(uid, "older")
			return "new", nil
		}}
		linker = NewGateLinker(t.Context(), opts)
		for range 2 {
			if gid, err := linker.LocateGate(t.Context(), 7); err != nil || gid != "new" {
				t.Fatal(miss, gid, err)
			}
		}
		if reads != 1 {
			t.Fatal("unnecessary location reads", reads)
		}
		_ = linker.Close()
	}
}
