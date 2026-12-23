package link

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/node"
	"github.com/dobyte/due/v2/locate"
	"github.com/dobyte/due/v2/registry"
)

func TestNodeEventSupersedesPendingOperation(t *testing.T) {
	for _, op := range []string{"locate", "miss", "ask", "bind", "unbind", "deleted"} {
		t.Run(op, func(t *testing.T) {
			var (
				count  int
				linker *NodeLinker
				opts   = baseLinkOptions()
				ctx    = t.Context()
			)
			opts.ID = "old"
			opts.WaitHandler = func() bool { count++; return true }
			opts.DoneHandler = func() bool { count--; return true }
			opts.Locator = &locatorStub{
				locateNodeFn: func(context.Context, int64, string) (string, error) {
					if op == "deleted" {
						linker.doDeleteSource(7, "room", "old")
					} else {
						linker.doStoreSource(7, "room", "new")
					}
					if op == "miss" {
						return "", errors.ErrNotFoundUserLocation
					}
					return "old", nil
				},
				bindNodeFn: func(context.Context, int64, string, string) error {
					linker.doStoreSource(7, "room", "old")
					linker.doStoreSource(7, "room", "new")
					return nil
				},
				unbindNodeFn: func(context.Context, int64, string, string) error {
					linker.doDeleteSource(7, "room", "new")
					linker.doStoreSource(7, "room", "new")
					return nil
				},
			}
			linker = NewNodeLinker(ctx, opts)
			defer linker.Close()
			linker.doStoreSource(7, "chat", "other")
			switch op {
			case "locate", "miss":
				if nid, err := linker.LocateNode(ctx, 7, "room"); err != nil || nid != "new" {
					t.Fatal(nid, err)
				}
			case "ask":
				if nid, ok, err := linker.AskNode(ctx, 7, "room", "new"); err != nil || !ok || nid != "new" {
					t.Fatal(nid, ok, err)
				}
			case "bind":
				if err := linker.BindNode(ctx, 7, "room", "old"); err != nil {
					t.Fatal(err)
				}
			case "unbind":
				if err := linker.UnbindNode(ctx, 7, "room", "new"); err != nil {
					t.Fatal(err)
				}
			case "deleted":
				if _, err := linker.LocateNode(ctx, 7, "room"); !errors.Is(err, errors.ErrNotFoundUserLocation) {
					t.Fatal(err)
				}
			}
			if nid, ok := linker.doLoadSource(7, "room"); ok != (op != "deleted") || ok && nid != "new" {
				t.Fatal("stale room binding", nid)
			}
			if nid, _ := linker.doLoadSource(7, "chat"); nid != "other" || count != 0 {
				t.Fatal("unrelated group changed or leaked wait", nid, count)
			}
			if sh := linker.shard(7); len(sh.reads)+len(sh.changes) != 0 {
				t.Fatal("pending operation leaked")
			}
		})
	}
}

func TestNodeRelocationBeforeSend(t *testing.T) {
	_, addr := startNodeServer(t, &nodeProviderStub{})
	var (
		lookups int
		sends   int
		opts    = baseLinkOptions()
		current = "new"
		linker  = NewNodeLinker(t.Context(), opts)
		service = nodeService("new", addr, registry.Route{ID: 12, Stateful: true})
		send    = func(context.Context, *node.Client) (bool, any, error) {
			sends++
			return false, nil, context.DeadlineExceeded
		}
	)
	defer linker.Close()
	opts.Locator = &locatorStub{locateNodeFn: func(context.Context, int64, string) (string, error) {
		lookups++
		return current, nil
	}}
	service.Alias = "room"
	linker.dispatcher.ReplaceServices(service)
	linker.doStoreSource(7, "room", "old")
	_, err := linker.doRPC(t.Context(), 12, 7, send)
	if !errors.Is(err, context.DeadlineExceeded) || sends != 1 || lookups != 1 {
		t.Fatal("missing relocation or ambiguous send replayed", err, sends, lookups)
	}
	current = "also-missing"
	linker.doStoreSource(7, "room", "old")
	_, err = linker.doRPC(t.Context(), 12, 7, send)
	if !errors.Is(err, errors.ErrNotFoundEndpoint) || sends != 1 || lookups != 2 {
		t.Fatal("relocation budget exceeded", err, sends, lookups)
	}
	if nid, ok := linker.doLoadSource(7, "room"); ok {
		t.Fatal("missing endpoint retained", nid)
	}
}

func TestIndirectOfflineRelocatesOnce(t *testing.T) {
	var (
		lookups  int
		linker   *GateLinker
		opts     = baseLinkOptions()
		current  = "new"
		explicit = &IsOnlineArgs{GID: "old", Kind: cluster.User, Target: 7}
	)
	opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
		lookups++
		return current, nil
	}}
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	_, oldAddr := startGateServer(t, &gateProviderStub{
		isOnlineFn: func(context.Context, cluster.Session, int64) (bool, error) { return false, nil },
	})
	_, newAddr := startGateServer(t, &gateProviderStub{
		isOnlineFn: func(context.Context, cluster.Session, int64) (bool, error) { return true, nil },
	})
	linker.dispatcher.ReplaceServices(gateService("old", oldAddr), gateService("new", newAddr))
	linker.rememberGate(7, "old")
	if online, err := linker.IsOnline(t.Context(), explicit); err != nil || online || lookups != 0 {
		t.Fatal("explicit GID relocated", online, err, lookups)
	}
	for i, gid := range []string{"new", "old", ""} {
		current = gid
		linker.rememberGate(7, "old")
		online, err := linker.IsOnline(t.Context(), &IsOnlineArgs{Kind: cluster.User, Target: 7})
		if err != nil || online != (gid == "new") || lookups != i+1 {
			t.Fatal("unexpected online result", gid, online, err, lookups)
		}
	}
}

func TestNodeConditionalUnbindDuringLookup(t *testing.T) {
	for _, removed := range []string{"old", "live"} {
		var (
			reads  int
			linker *NodeLinker
			opts   = baseLinkOptions()
		)
		opts.Locator = &locatorStub{locateNodeFn: func(ctx context.Context, uid int64, name string) (string, error) {
			reads++
			if reads == 1 {
				if err := linker.UnbindNode(ctx, uid, name, removed); err != nil {
					t.Fatal(err)
				}
			}
			return "live", nil
		}}
		linker = NewNodeLinker(t.Context(), opts)
		nid, err := linker.LocateNode(t.Context(), 7, "room")
		_ = linker.Close()
		if err != nil || nid != "live" || (removed == "old" && reads != 1) || (removed == "live" && reads != 2) {
			t.Fatal(removed, nid, reads, err)
		}
	}
}

func TestNodeOverlappingBindWithFailure(t *testing.T) {
	var (
		linker *NodeLinker
		reads  int
		opts   = baseLinkOptions()
	)
	opts.Locator = &locatorStub{
		bindNodeFn: func(ctx context.Context, uid int64, name, nid string) error {
			if nid == "bad" {
				return errors.ErrUnknownError
			}
			if err := linker.BindNode(ctx, uid, name, "bad"); !errors.Is(err, errors.ErrUnknownError) {
				t.Fatal(err)
			}
			return nil
		},
		locateNodeFn: func(context.Context, int64, string) (string, error) { reads++; return "new", nil },
	}
	linker = NewNodeLinker(t.Context(), opts)
	defer linker.Close()
	linker.doStoreSource(7, "room", "old")
	if err := linker.BindNode(t.Context(), 7, "room", "new"); err != nil {
		t.Fatal(err)
	}
	if nid, err := linker.LocateNode(t.Context(), 7, "room"); nid != "new" || err != nil || reads != 1 {
		t.Fatal(nid, err, reads)
	}
}

type gapWatcher struct{ *locateWatcherStub }

func (w gapWatcher) NextWithReset() ([]*locate.Event, bool, error) {
	events, err := w.Next()
	return events, err == nil, err
}

func TestLocationGapRechecksIdleLocalWaits(t *testing.T) {
	var (
		waits    atomic.Int32
		attempts atomic.Int32
		watcher  = gapWatcher{&locateWatcherStub{steps: make(chan locateWatchStep, 1)}}
		opts     = baseLinkOptions()
	)
	opts.ID = "old"
	opts.WaitHandler = func() bool { waits.Add(1); return true }
	opts.DoneHandler = func() bool { waits.Add(-1); return true }
	opts.Locator = &locatorStub{
		watchFn: func(context.Context, ...string) (locate.Watcher, error) { return watcher, nil },
		locateNodeFn: func(_ context.Context, uid int64, _ string) (string, error) {
			if uid == 9 {
				return "", errors.ErrNotFoundUserLocation
			}
			if attempts.Add(1) == 1 {
				return "", context.DeadlineExceeded
			}
			return "new", nil
		},
	}
	linker := NewNodeLinker(t.Context(), opts)
	defer linker.Close()
	linker.doStoreSource(7, "room", "old")
	linker.doStoreSource(9, "room", "old")
	linker.doStoreSource(10, "room", "remote")
	linker.WatchUserLocate()
	watcher.steps <- locateWatchStep{events: []*locate.Event{{UID: 8, Type: locate.BindNode, InsName: "room", InsID: "new"}}}
	if !waitFor(t, 2*time.Second, func() bool { return waits.Load() == 0 }) {
		t.Fatal("local counts not reconciled", waits.Load())
	}
	if _, ok := linker.doLoadSource(10, "room"); ok {
		t.Fatal("kept stale remote binding")
	}
	if nid, ok, err := linker.AskNode(t.Context(), 7, "room", "old"); nid != "new" || ok || err != nil || attempts.Load() != 2 {
		t.Fatal("stale owner accepted", nid, ok, err)
	}
	if nid, _ := linker.doLoadSource(8, "room"); nid != "new" {
		t.Fatal("event accompanying reset was lost")
	}
}

func TestGateGapInvalidatesInFlightRead(t *testing.T) {
	var (
		linker *GateLinker
		reads  int
		opts   = baseLinkOptions()
	)
	opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
		reads++
		if reads == 1 {
			linker.resetLocations()
			return "old", nil
		}
		return "new", nil
	}}
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.rememberGate(8, "old")
	if gid, err := linker.LocateGate(t.Context(), 7); gid != "new" || err != nil || reads != 2 {
		t.Fatal(gid, err, reads)
	}
	if _, ok := linker.sources.Load(int64(8)); ok {
		t.Fatal("stale gate was retained")
	}
}

func TestContestedLocalBindKeepsWaitUntilConfirmed(t *testing.T) {
	var (
		linker *NodeLinker
		waits  atomic.Int32
		reads  atomic.Int32
		opts   = baseLinkOptions()
		resume = make(chan struct{})
	)
	opts.ID = "local"
	opts.WaitHandler = func() bool { waits.Add(1); return true }
	opts.DoneHandler = func() bool { waits.Add(-1); return true }
	opts.Locator = &locatorStub{
		bindNodeFn: func(ctx context.Context, uid int64, name, nid string) error {
			if nid == "local" {
				return nil
			}
			if err := linker.BindNode(ctx, uid, name, "local"); err != nil {
				t.Fatal(err)
			}
			return errors.ErrUnknownError
		},
		locateNodeFn: func(ctx context.Context, _ int64, _ string) (string, error) {
			if reads.Add(1) == 1 {
				return "", context.DeadlineExceeded
			}
			select {
			case <-resume:
				return "remote", nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	}
	linker = NewNodeLinker(t.Context(), opts)
	defer linker.Close()
	if err := linker.BindNode(t.Context(), 7, "room", "failed"); !errors.Is(err, errors.ErrUnknownError) {
		t.Fatal(err)
	}
	if waits.Load() != 1 {
		t.Fatal("local bind was not counted while ownership was uncertain")
	}
	close(resume)
	if !waitFor(t, time.Second, func() bool { return waits.Load() == 0 }) {
		t.Fatal("ownership was never reconciled")
	}
	if nid, ok := linker.doLoadSource(7, "room"); !ok || nid != "remote" {
		t.Fatal(nid, ok)
	}
}
