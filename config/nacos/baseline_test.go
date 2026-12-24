package nacos

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/config"
	"github.com/dobyte/due/v2/errors"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/util"
)

// Pause registration so an ordinary query can run after the configurator
// applies its startup load but before the first reconciliation.
type delayedWatchSource struct {
	*Source
	resume chan struct{}
}

func (s *delayedWatchSource) Watch(ctx context.Context) (config.Watcher, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.resume:
		return s.Source.Watch(ctx)
	}
}

func newWatchTestSource(t *testing.T, opts ...Option) *Source {
	t.Helper()
	source, ok := NewSource(opts...).(*Source)
	if !ok {
		t.Fatal("unexpected source type")
	}
	return source
}

func catalog(content string) *model.ConfigPage {
	page := &model.ConfigPage{PageNumber: 1, PageItems: []model.ConfigItem{}}
	if content != "" {
		page.TotalCount = 1
		page.PagesAvailable = 1
		page.PageItems = []model.ConfigItem{{DataId: "app.json", Md5: util.Md5(content)}}
	}
	return page
}

func TestConfiguratorQueryBeforeWatch(t *testing.T) {
	const (
		before = `{"value":"v1"}`
		after  = `{"value":"v2"}`
	)
	for _, tc := range []struct {
		name      string
		initial   string
		current   string
		loadErr   error
		wantCalls int32
	}{
		{"changed", before, after, nil, 1},
		{"added", "", after, nil, 1},
		{"removed", before, "", nil, 1},
		{"unchanged", before, before, nil, 0},
		{"startup failure", "", after, errors.New("unavailable"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var (
					calls  atomic.Int32
					client = &changeClient{stubConfigClient: &stubConfigClient{page: catalog(tc.initial), searchErr: tc.loadErr}, current: tc.initial}
					source = &delayedWatchSource{Source: newWatchTestSource(t, WithClient(client), WithFiles("*")), resume: make(chan struct{})}
					cfg    = config.NewConfigurator(config.WithSources(source))
				)
				defer cfg.Close()
				cfg.Watch(func(...string) { calls.Add(1) }, "app")
				synctest.Wait()
				if len(source.activeWatchers()) != 0 {
					t.Fatal("configurator bypassed the decorated Watch method")
				}
				client.current = tc.current
				client.searchErr = nil
				client.page = catalog(tc.current)
				items, err := cfg.Load(t.Context(), Name)
				if err != nil || len(items) != client.page.TotalCount || (len(items) > 0 && string(items[0].Content) != tc.current) {
					t.Fatalf("query = %v, %v", items, err)
				}
				if cfg.Has("app") != (tc.initial != "") || (tc.initial != "" && cfg.Get("app.value").String() != "v1") || calls.Load() != 0 {
					t.Fatal("ordinary query changed the value store or triggered a callback")
				}
				close(source.resume)
				synctest.Wait()
				if cfg.Has("app") != (tc.current != "") || (tc.current == after && cfg.Get("app.value").String() != "v2") {
					t.Fatalf("after reconciliation: app=%v, want %s", cfg.Get("app"), tc.current)
				}
				time.Sleep(3 * refreshInterval)
				synctest.Wait()
				if got := calls.Load(); got != tc.wantCalls {
					t.Fatalf("callbacks = %d, want %d", got, tc.wantCalls)
				}
			})
		})
	}
}

func TestDirectWatchAndConfiguratorReopen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			client = &changeClient{stubConfigClient: &stubConfigClient{}, current: "v1"}
			source = newWatchTestSource(t, WithClient(client), WithFiles("app.json"))
		)
		defer source.Close()
		load := func() []*config.Configuration {
			t.Helper()
			items, err := source.Load(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			return items
		}
		open := func(ctx context.Context, wantPending bool) *watcher {
			t.Helper()
			sub, err := source.Watch(ctx)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			w, ok := sub.(*watcher)
			if !ok || (len(w.pending) > 0) != wantPending {
				t.Fatalf("unexpected watch state, want pending = %t", wantPending)
			}
			return w
		}
		check := func(w *watcher, want string) {
			t.Helper()
			items, err := w.Next()
			if err != nil || len(items) != 1 || string(items[0].Content) != want || items[0].Deleted != (want == "") {
				t.Fatalf("Next = %v, %v, want %q", items, err, want)
			}
		}

		ctx := source.WithWatchSnapshot(t.Context(), load())
		synctest.Wait()
		client.current = "v2"
		load()
		direct := open(t.Context(), false)
		w := open(ctx, true)
		check(w, "v2")
		_ = w.Stop()
		w = open(ctx, false)

		// A coalesced update pending at Stop was never delivered to this consumer.
		for _, value := range []string{"v3", "v4"} {
			client.current = value
			client.listener("", "", "app.json", value)
			synctest.Wait()
		}
		check(direct, "v4")
		_ = w.Stop()
		load()
		w = open(ctx, true)
		check(w, "v4")
		client.current = ""
		client.listener("", "", "app.json", "")
		synctest.Wait()
		check(w, "")
		_ = w.Stop()
		open(ctx, false)
	})
}

type secondSource struct{ *Source }

func (*secondSource) Name() string { return "second" }

func TestQueryDoesNotReplayOverAnotherSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const initial = `{"value":"first"}`
		var (
			calls  atomic.Int32
			first  = &changeClient{stubConfigClient: &stubConfigClient{}, current: initial}
			second = &changeClient{stubConfigClient: &stubConfigClient{}, current: `{"value":"second"}`}
			a      = &delayedWatchSource{Source: newWatchTestSource(t, WithClient(first), WithFiles("app.json")), resume: make(chan struct{})}
			b      = &secondSource{newWatchTestSource(t, WithClient(second), WithFiles("app.json"))}
			cfg    = config.NewConfigurator(config.WithSources(a, b))
		)
		defer cfg.Close()
		cfg.Watch(func(...string) { calls.Add(1) }, "app")
		synctest.Wait()
		first.current = `{"value":"transient"}`
		if _, err := cfg.Load(t.Context(), Name); err != nil {
			t.Fatal(err)
		}
		first.current = initial
		close(a.resume)
		synctest.Wait()
		if cfg.Get("app.value").String() != "second" || calls.Load() != 0 {
			t.Fatal("unchanged first source overwrote the second source")
		}

		// Each source now delivers an update. Reopening the first source
		// must not replay its already delivered value over the latest owner.
		first.current = `{"value":"first-new"}`
		first.listener("", "", "app.json", first.current)
		synctest.Wait()
		second.current = `{"value":"second-new"}`
		second.listener("", "", "app.json", second.current)
		synctest.Wait()
		watchers := a.activeWatchers()
		if len(watchers) != 1 || calls.Load() != 2 {
			t.Fatalf("watchers = %d, callbacks = %d", len(watchers), calls.Load())
		}
		_ = watchers[0].Stop()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(a.activeWatchers()) != 1 || cfg.Get("app.value").String() != "second-new" || calls.Load() != 2 {
			t.Fatal("reopened watcher failed to resume from its delivered value")
		}
		first.current = ""
		first.listener("", "", "app.json", "")
		synctest.Wait()
		if cfg.Get("app.value").String() != "second-new" || calls.Load() != 2 {
			t.Fatal("deleting from the first source removed the second source's value")
		}
	})
}
