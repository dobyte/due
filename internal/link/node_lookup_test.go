package link

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/errors"
)

func TestNodeGroupedSources(t *testing.T) {
	const (
		uid  int64 = 7
		peer       = uid + sourceShardNum
	)
	var (
		l  = newNodeLinker()
		sh = l.shard(uid)
	)
	defer l.Close()
	l.doStoreSource(uid, "room", "a")
	l.doStoreSource(peer, "room", "b")
	l.doStoreSource(uid, "player", "c")
	l.doDeleteSource(uid, "room", "a")
	if id, ok := l.doLoadSource(peer, "room"); !ok || id != "b" {
		t.Fatal("another user lost its binding")
	}
	l.evictRoute(peer, "room", "b")
	if _, ok := sh.sources["room"]; ok {
		t.Fatal("empty group retained")
	}
	if id, ok := l.doLoadSource(uid, "player"); !ok || id != "c" {
		t.Fatal("another group lost its binding")
	}
	l.resetLocations()
	if len(sh.sources) != 0 {
		t.Fatal("reset retained cached locations")
	}
}

func TestNodeSharedLookup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		nid     string
		failure error
		want    error
	}{
		{"success", "live", nil, nil},
		{"empty", "", nil, errors.ErrNotFoundUserLocation},
		{"missing", "", errors.ErrNotFoundUserLocation, errors.ErrNotFoundUserLocation},
		{"failure", "", errors.ErrUnknownError, errors.ErrUnknownError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					calls atomic.Int32
					wg    sync.WaitGroup
					opts  = baseLinkOptions()
				)
				opts.Locator = &locatorStub{locateNodeFn: func(context.Context, int64, string) (string, error) {
					if calls.Add(1) > 1 {
						return "fresh", nil
					}
					time.Sleep(time.Second)
					return tc.nid, tc.failure
				}}
				l := NewNodeLinker(t.Context(), opts)
				defer l.Close()
				for range 32 {
					wg.Go(func() {
						id, err := l.LocateNode(t.Context(), 7, "room")
						if id != tc.nid || !errors.Is(err, tc.want) {
							t.Errorf("id=%q err=%v", id, err)
						}
					})
				}
				wg.Wait()
				if calls.Load() != 1 {
					t.Fatalf("lookups=%d", calls.Load())
				}
				if len(l.shard(7).reads) != 0 {
					t.Fatal("completed lookup retained")
				}
				id, err := l.LocateNode(t.Context(), 7, "room")
				if err != nil {
					t.Fatal(err)
				}
				if tc.want == nil {
					if id != "live" || calls.Load() != 1 {
						t.Fatal("successful result not cached")
					}
				} else if id != "fresh" || calls.Load() != 2 {
					t.Fatal("negative result cached")
				}
			})
		})
	}
}

// Keep the first read in flight until the waiter has acted on the change.
func TestNodeLookupHandoff(t *testing.T) {
	for _, scenario := range []string{"cancel leader", "cancel waiter", "rebind", "reset", "unbind", "panic"} {
		t.Run(scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					wg                   sync.WaitGroup
					calls                atomic.Int32
					opts                 = baseLinkOptions()
					release              = make(chan struct{})
					leader, cancelLeader = context.WithCancel(t.Context())
					waiter, cancelWaiter = context.WithCancel(t.Context())
				)
				defer cancelLeader()
				defer cancelWaiter()
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				opts.Locator = &locatorStub{locateNodeFn: func(ctx context.Context, uid int64, name string) (string, error) {
					if calls.Add(1) > 1 {
						return "fresh", nil
					}
					select {
					case <-ctx.Done():
						return "", ctx.Err()
					case <-release:
						if scenario == "panic" {
							panic("locator failure")
						}
						return "old", nil
					}
				}}
				l := NewNodeLinker(t.Context(), opts)
				defer l.Close()
				wg.Go(func() {
					if scenario == "panic" {
						defer func() {
							if recover() != "locator failure" {
								t.Error("locator panic not propagated")
							}
						}()
					}
					id, err := l.LocateNode(leader, 7, "room")
					switch scenario {
					case "cancel leader":
						if !errors.Is(err, context.Canceled) {
							t.Error("leader not canceled", err)
						}
					case "cancel waiter":
						if err != nil || id != "old" {
							t.Error("waiter affected leader", id, err)
						}
					default:
						if err != nil || id != "fresh" {
							t.Error("stale leader result", id, err)
						}
					}
				})
				synctest.Wait()
				var finished bool
				wg.Go(func() {
					id, err := l.LocateNode(waiter, 7, "room")
					if scenario == "cancel waiter" {
						if !errors.Is(err, context.Canceled) {
							t.Error("waiter not canceled", err)
						}
					} else if id != "fresh" || err != nil {
						t.Error("unexpected waiter result", id, err)
					}
					finished = true
				})
				synctest.Wait()
				if calls.Load() != 1 || finished {
					t.Error("waiter did not join")
				}
				switch scenario {
				case "cancel leader":
					cancelLeader()
				case "cancel waiter":
					cancelWaiter()
				case "rebind":
					l.doStoreSource(7, "room", "fresh")
				case "reset":
					l.resetLocations()
				case "unbind":
					l.doDeleteSource(7, "room", "old")
					unblock()
				case "panic":
					unblock()
				}
				synctest.Wait()
				if !finished {
					t.Error("waiter did not wake")
				}
				unblock()
				wg.Wait()
				want := int32(2)
				if scenario == "rebind" || scenario == "cancel waiter" {
					want = 1
				}
				if got := calls.Load(); got != want {
					t.Errorf("lookup calls=%d, want %d", got, want)
				}
				if len(l.shard(7).reads) != 0 {
					t.Fatal("pending lookup retained")
				}
			})
		})
	}
}

func TestNodeLookupRepeatedReset(t *testing.T) {
	var (
		l     *NodeLinker
		calls int
		opts  = baseLinkOptions()
	)
	opts.Locator = &locatorStub{locateNodeFn: func(context.Context, int64, string) (string, error) {
		calls++
		l.resetLocations()
		return "stale", nil
	}}
	l = NewNodeLinker(t.Context(), opts)
	defer l.Close()
	if _, err := l.LocateNode(t.Context(), 7, "room"); !errors.Is(err, errors.ErrNotFoundUserLocation) || calls != 2 {
		t.Fatal("unexpected retry count", calls, err)
	}
	if _, ok := l.doLoadSource(7, "room"); ok {
		t.Fatal("stale location cached")
	}
}

func BenchmarkNodeLocationChurn(b *testing.B) {
	const users = 100000
	var (
		uid int64
		l   = newNodeLinker()
	)
	defer l.Close()
	for i := range users {
		l.doStoreSource(int64(i+1), "room", "n1")
	}
	b.ReportAllocs()
	for b.Loop() {
		uid = (uid + 7919) % users
		l.doDeleteSource(uid+1, "room", "n1")
		l.doStoreSource(uid+1, "room", "n1")
	}
}
