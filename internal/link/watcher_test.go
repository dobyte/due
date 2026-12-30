package link

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/locate"
	"github.com/dobyte/due/v2/registry"
)

// terminalRegistryWatcher returns a snapshot followed by a permanent error.
type terminalRegistryWatcher struct {
	services  []*registry.ServiceInstance
	err       error
	nextCalls atomic.Int32
	stopCalls atomic.Int32
	stopped   chan struct{}
}

func (w *terminalRegistryWatcher) Next() ([]*registry.ServiceInstance, error) {
	if w.nextCalls.Add(1) == 1 {
		return w.services, nil
	}
	return nil, w.err
}

func (w *terminalRegistryWatcher) Stop() error {
	if w.stopCalls.Add(1) == 1 {
		close(w.stopped)
	}
	return nil
}

func TestLinkerWatchClusterInstanceStopsOnTerminalError(t *testing.T) {
	linkers := []struct {
		name    string
		service *registry.ServiceInstance
		new     func(context.Context, *Options) (func(), func(string) bool)
	}{
		{
			name:    "node",
			service: nodeService("node-1", "127.0.0.1:1"),
			new: func(ctx context.Context, opts *Options) (func(), func(string) bool) {
				linker := NewNodeLinker(ctx, opts)
				return linker.WatchClusterInstance, linker.HasNode
			},
		},
		{
			name:    "gate",
			service: gateService("gate-1", "127.0.0.1:1"),
			new: func(ctx context.Context, opts *Options) (func(), func(string) bool) {
				linker := NewGateLinker(ctx, opts)
				return linker.WatchClusterInstance, linker.HasGate
			},
		},
	}
	errorsToReturn := []struct {
		name string
		err  error
	}{
		{name: "watcher stopped", err: errors.ErrWatcherStopped},
		{name: "wrapped watcher stopped", err: fmt.Errorf("registry watch failed: %w", errors.ErrWatcherStopped)},
		{name: "context canceled", err: context.Canceled},
		{name: "wrapped context canceled", err: fmt.Errorf("registry watch failed: %w", context.Canceled)},
	}

	for _, linker := range linkers {
		t.Run(linker.name, func(t *testing.T) {
			for _, terminalError := range errorsToReturn {
				t.Run(terminalError.name, func(t *testing.T) {
					ctx, cancel := context.WithCancel(context.Background())
					watcher := &terminalRegistryWatcher{
						services: []*registry.ServiceInstance{linker.service},
						err:      terminalError.err,
						stopped:  make(chan struct{}),
					}
					t.Cleanup(func() {
						cancel()
						select {
						case <-watcher.stopped:
						case <-time.After(time.Second):
							t.Error("watcher was not stopped during cleanup")
						}
					})

					opts := baseLinkOptions()
					opts.Registry = &registryStub{watchFn: func(context.Context, string) (registry.Watcher, error) {
						return watcher, nil
					}}
					start, hasService := linker.new(ctx, opts)
					start()

					select {
					case <-watcher.stopped:
					case <-time.After(time.Second):
						t.Fatal("watcher kept polling after a terminal error")
					}

					if got := watcher.nextCalls.Load(); got != 2 {
						t.Errorf("Next called %d times, want one snapshot and one terminal error", got)
					}
					if got := watcher.stopCalls.Load(); got != 1 {
						t.Errorf("Stop called %d times, want 1", got)
					}
					if !hasService(linker.service.ID) {
						t.Error("the last service snapshot was lost")
					}
				})
			}
		})
	}
}

func TestLinkerRetiresOnlyAfterSuccessfulEmptySnapshot(t *testing.T) {
	for _, kind := range []string{"node", "gate"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const addr = "127.0.0.1:12345"
				var (
					build func() (any, error)
					w     = &registryWatcherStub{steps: make(chan registryWatchStep, 1)}
					opts  = baseLinkOptions()
				)
				opts.ConnNum = 0 // Exercise the cache without real network I/O.
				opts.Registry = &registryStub{watchFn: func(context.Context, string) (registry.Watcher, error) {
					return w, nil
				}}
				if kind == "node" {
					l := NewNodeLinker(t.Context(), opts)
					defer l.Close()
					build = func() (any, error) { return l.builder.Build(addr) }
					l.WatchClusterInstance()
				} else {
					l := NewGateLinker(t.Context(), opts)
					defer l.Close()
					build = func() (any, error) { return l.builder.Build(addr) }
					l.WatchClusterInstance()
				}
				w.steps <- registryWatchStep{services: []*registry.ServiceInstance{{ID: kind, Endpoint: "drpc://" + addr}}}
				synctest.Wait()
				first, err := build()
				if err != nil {
					t.Fatal(err)
				}
				w.steps <- registryWatchStep{err: context.DeadlineExceeded}
				time.Sleep(time.Minute)
				if got, err := build(); err != nil || got != first {
					t.Fatalf("watch error retired the last good snapshot: %v", err)
				}
				w.steps <- registryWatchStep{}
				time.Sleep(time.Minute)
				if got, err := build(); err != nil || got == first {
					t.Fatalf("empty snapshot failed to retire the client: %v", err)
				}
			})
		})
	}
}

type blockingWatch[T any] struct {
	done   chan struct{}
	stops  atomic.Int32
	exited atomic.Bool
}

func (w *blockingWatch[T]) Next() ([]*T, error) {
	<-w.done
	w.exited.Store(true)
	return nil, errors.ErrWatcherStopped
}

func (w *blockingWatch[T]) Stop() error {
	if w.stops.Add(1) == 1 {
		close(w.done)
	}
	return nil
}

func TestLinkerStopsBlockedWatchers(t *testing.T) {
	for _, parentFirst := range []bool{false, true} {
		for _, node := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				var (
					linker interface {
						WatchUserLocate()
						WatchClusterInstance()
						Close() error
					}
					locations = &blockingWatch[locate.Event]{done: make(chan struct{})}
					instances = &blockingWatch[registry.ServiceInstance]{done: make(chan struct{})}
					opts      = baseLinkOptions()
				)
				opts.Locator = &locatorStub{watchFn: func(context.Context, ...string) (locate.Watcher, error) { return locations, nil }}
				opts.Registry = &registryStub{watchFn: func(context.Context, string) (registry.Watcher, error) { return instances, nil }}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if node {
					linker = NewNodeLinker(ctx, opts)
				} else {
					linker = NewGateLinker(ctx, opts)
				}
				linker.WatchUserLocate()
				linker.WatchClusterInstance()
				synctest.Wait()
				if parentFirst {
					cancel()
					synctest.Wait()
					if !locations.exited.Load() || !instances.exited.Load() {
						t.Fatal("parent cancellation left Next blocked")
					}
				}
				for range 2 {
					if err := linker.Close(); err != nil {
						t.Fatal(err)
					}
				}
				linker.WatchUserLocate()
				linker.WatchClusterInstance()
				synctest.Wait()
				if !locations.exited.Load() || !instances.exited.Load() || locations.stops.Load() != 1 || instances.stops.Load() != 1 {
					t.Fatal("each watch must be stopped and joined exactly once")
				}
			})
		}
	}
}

func TestLinkerCloseDuringWatchRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			linker  *GateLinker
			opts    = baseLinkOptions()
			watcher = &blockingWatch[registry.ServiceInstance]{done: make(chan struct{})}
		)
		opts.Registry = &registryStub{watchFn: func(ctx context.Context, _ string) (registry.Watcher, error) {
			<-ctx.Done()
			return watcher, nil
		}}
		linker = NewGateLinker(t.Context(), opts)
		go linker.WatchClusterInstance()
		synctest.Wait()
		if err := linker.Close(); err != nil || watcher.stops.Load() != 1 {
			t.Fatalf("late registration leaked: stops=%d, err=%v", watcher.stops.Load(), err)
		}
	})
}
