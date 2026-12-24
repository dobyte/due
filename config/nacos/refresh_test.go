package nacos

import (
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/config"
	"github.com/dobyte/due/v2/errors"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/util"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

func TestExactFileWatchSurvivesWildcardFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			failure = errors.New("catalog unavailable")
			client  = &stubConfigClient{getContent: "{\"a\":1}", searchErr: failure}
			source  = newWatchTestSource(t, WithClient(client), WithFiles("app.json", "rooms/*.json"))
			cfg     = config.NewConfigurator(config.WithSources(source))
		)
		defer cfg.Close()
		synctest.Wait()
		if cfg.Get("app.a").Int() != 1 || client.listenCalls.Load() != 1 {
			t.Fatal("exact file not recovered on failed startup")
		}
		if items, err := source.Load(t.Context()); !errors.Is(err, failure) || len(items) != 0 {
			t.Fatalf("partial full load: %v %v", items, err)
		}
		client.getContent = "{\"a\":2}"
		source.rescan <- struct{}{}
		synctest.Wait()
		if cfg.Get("app.a").Int() != 2 || client.listenCalls.Load() != 1 {
			t.Fatal("exact file not reconciled during catalog failure")
		}
		client.searchErr = nil
		client.page = catalog(client.getContent)
		client.page.PageItems[0].DataId = "rooms/table.json"
		source.rescan <- struct{}{}
		synctest.Wait()
		if cfg.Get("table.a").Int() != 2 || client.listenCalls.Load() != 2 {
			t.Fatal("wildcard file not restored after catalog recovery")
		}
		client.searchErr = failure
		client.getContent = "{\"a\":3}"
		source.rescan <- struct{}{}
		synctest.Wait()
		if cfg.Get("app.a").Int() != 3 || cfg.Get("table.a").Int() != 2 || len(source.listening) != 2 {
			t.Fatal("catalog failure dropped wildcard state or stalled point reads")
		}
	})
}

type slowDeletionClient struct {
	*stubConfigClient
	cleared  bool
	app      string
	restored atomic.Value
	first    chan string
	probes   atomic.Int32
}

func (c *slowDeletionClient) GetConfig(p vo.ConfigParam) (string, error) {
	switch {
	case p.DataId == "app.json":
		return c.app, nil
	case p.DataId == c.restored.Load():
		return "{\"a\":3}", nil
	case !c.cleared:
		return "{\"a\":1}", nil
	}
	if c.probes.Add(1) == 1 {
		c.first <- p.DataId
	}
	time.Sleep(300 * time.Millisecond)
	return "", nil
}

func (c *slowDeletionClient) SearchConfig(p vo.SearchConfigParam) (*model.ConfigPage, error) {
	if c.cleared {
		return catalog(c.app), nil
	}
	page := &model.ConfigPage{PageNumber: p.PageNo, PagesAvailable: 6, TotalCount: 101}
	for i := range 101 {
		if i/p.PageSize+1 != p.PageNo {
			continue
		}
		item := model.ConfigItem{DataId: fmt.Sprintf("f%d.json", i), Md5: util.Md5(c.app)}
		if i == 0 {
			item.DataId = "app.json"
		}
		page.PageItems = append(page.PageItems, item)
	}
	return page, nil
}

func TestDeletionProbesDoNotBlockOrOverwriteUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			restored string
			client   = &slowDeletionClient{stubConfigClient: &stubConfigClient{}, app: "{\"a\":1}", first: make(chan string, 1)}
			source   = newWatchTestSource(t, WithClient(client), WithFiles("*"))
			cfg      = config.NewConfigurator(config.WithSources(source))
		)
		defer cfg.Close()
		synctest.Wait()
		client.cleared = true
		source.rescan <- struct{}{}
		synctest.Wait()
		if count := client.probes.Load(); count <= 1 || count >= loadConcurrency {
			t.Fatalf("unexpected concurrent deletion checks: %d", count)
		}
		restored = <-client.first
		client.restored.Store(restored)
		client.app = "{\"a\":2}"
		source.onChange("", "", "app.json", client.app)
		source.onChange("", "", restored, "")
		synctest.Wait()
		if cfg.Get("app.a").Int() != 2 {
			t.Fatal("listener update blocked behind deletion probes")
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if client.probes.Load() != 100 || len(source.listening) != 2 {
			t.Fatalf("probes=%d listeners=%d", client.probes.Load(), len(source.listening))
		}
		if cfg.Get(source.conv(restored, "").Name+".a").Int() != 3 {
			t.Fatal("late deletion probe overwrote a newer callback")
		}
	})
}

type recreatingClient struct {
	*changeClient
}

func (c *recreatingClient) CancelListenConfig(p vo.ConfigParam) error {
	c.canceled++
	if c.canceled == 1 {
		c.current = `{"a":2}`
		c.searchErr = errors.New("list unavailable")
		c.listener("", "", p.DataId, c.current)
	}
	return nil
}

func TestRecreateDuringListenerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const initial = `{"a":1}`
		var (
			client = &recreatingClient{&changeClient{
				stubConfigClient: &stubConfigClient{page: catalog(initial)},
				current:          initial,
			}}
			source = newWatchTestSource(t, WithClient(client), WithFiles("*.json"))
			cfg    = config.NewConfigurator(config.WithSources(source))
		)
		defer cfg.Close()
		synctest.Wait()
		client.current = ""
		client.page = catalog("")
		source.rescan <- struct{}{}
		synctest.Wait()
		if client.canceled != 1 || cfg.Get("app.a").Int() != 2 || len(source.listening) != 1 {
			t.Fatal("recreation was lost during listener cancellation")
		}
		time.Sleep(3 * refreshInterval)
		client.current = `{"a":3}`
		client.listener("", "", "app.json", client.current)
		synctest.Wait()
		if cfg.Get("app.a").Int() != 3 {
			t.Fatal("recreated file stopped updating during catalog outage")
		}
	})
}

type catalogDelayClient struct {
	*changeClient
	content atomic.Value
}

func (c *catalogDelayClient) GetConfig(vo.ConfigParam) (string, error) {
	if content, ok := c.content.Load().(string); ok {
		return content, nil
	}
	return `{"a":1}`, nil
}

func TestBlockedCatalogDoesNotDelayExactRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			scans  atomic.Int32
			client = &catalogDelayClient{changeClient: &changeClient{stubConfigClient: &stubConfigClient{}}}
			source = newWatchTestSource(t, WithClient(client), WithFiles("app.json", "rooms/*.json"))
			cfg    = config.NewConfigurator(config.WithSources(source))
		)
		defer cfg.Close()
		synctest.Wait()
		client.searchFunc = func(vo.SearchConfigParam) (*model.ConfigPage, error) {
			scans.Add(1)
			time.Sleep(2 * refreshInterval)
			return nil, errors.New("list timeout")
		}
		source.rescan <- struct{}{}
		synctest.Wait()
		client.content.Store(`{"a":2}`)
		client.listener("", "", "app.json", "")
		synctest.Wait()
		if cfg.Get("app.a").Int() != 2 {
			t.Fatal("callback blocked on catalog")
		}
		client.content.Store(`{"a":3}`)
		time.Sleep(refreshInterval)
		synctest.Wait()
		if cfg.Get("app.a").Int() != 3 || scans.Load() != 1 {
			t.Fatal("periodic refresh delayed or overlapping scans started")
		}
	})
}

type slowContentClient struct {
	*catalogDelayClient
	started atomic.Int32
	release chan struct{}
}

func (c *slowContentClient) GetConfig(p vo.ConfigParam) (string, error) {
	if p.DataId == "app.json" {
		return c.catalogDelayClient.GetConfig(p)
	}
	c.started.Add(1)
	<-c.release
	return `{"a":3}`, nil
}

func TestWildcardReadsLeaveRoomForExactRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			base   = &changeClient{stubConfigClient: &stubConfigClient{page: catalog("")}}
			client = &slowContentClient{
				catalogDelayClient: &catalogDelayClient{changeClient: base},
				release:            make(chan struct{}),
			}
			page   = &model.ConfigPage{TotalCount: loadConcurrency, PageNumber: 1, PagesAvailable: 1}
			source = newWatchTestSource(t, WithClient(client), WithFiles("app.json", "rooms/*.json"))
			cfg    = config.NewConfigurator(config.WithSources(source))
		)
		defer cfg.Close()
		defer close(client.release)
		synctest.Wait()
		for i := range loadConcurrency {
			page.PageItems = append(page.PageItems, model.ConfigItem{DataId: fmt.Sprintf("rooms/%d.json", i), Md5: util.Md5(`{"a":3}`)})
		}
		client.page = page
		source.rescan <- struct{}{}
		synctest.Wait()
		if n := client.started.Load(); n != loadConcurrency-2 {
			t.Fatalf("concurrent wildcard reads = %d", n)
		}
		client.content.Store(`{"a":2}`)
		source.onChange("", "", "app.json", "")
		synctest.Wait()
		if cfg.Get("app.a").Int() != 2 {
			t.Fatal("exact callback blocked on wildcard content")
		}
		client.content.Store(`{"a":3}`)
		time.Sleep(refreshInterval)
		synctest.Wait()
		if cfg.Get("app.a").Int() != 3 || client.started.Load() != loadConcurrency-2 {
			t.Fatal("periodic refresh blocked or duplicated wildcard reads")
		}
	})
}

type interruptedReadClient struct {
	*changeClient
	interrupt bool
	failed    bool
	stale     string
}

func (c *interruptedReadClient) GetConfig(p vo.ConfigParam) (string, error) {
	if c.failed {
		return "", errors.New("point read unavailable")
	}
	if c.interrupt {
		c.interrupt = false
		c.failed = true
		c.current = `{"a":2}`
		c.listener("", "", p.DataId, c.current)
		return c.stale, nil
	}
	return c.current, nil
}

func TestCallbackInvalidatesInFlightExactRead(t *testing.T) {
	for _, stale := range []string{"", `{"a":0}`} {
		synctest.Test(t, func(t *testing.T) {
			var (
				client = &interruptedReadClient{changeClient: &changeClient{stubConfigClient: &stubConfigClient{}, current: `{"a":1}`}, stale: stale}
				source = newWatchTestSource(t, WithClient(client), WithFiles("app.json"))
				cfg    = config.NewConfigurator(config.WithSources(source))
			)
			defer cfg.Close()
			synctest.Wait()
			client.interrupt = true
			source.rescan <- struct{}{}
			synctest.Wait()
			if !client.failed || cfg.Get("app.a").Int() != 1 {
				t.Fatalf("stale result %q replaced the last valid value", stale)
			}
			client.failed = false
			source.rescan <- struct{}{}
			synctest.Wait()
			if cfg.Get("app.a").Int() != 2 {
				t.Fatal("latest value was not recovered")
			}
		})
	}
}

type rearmClient struct {
	*recreatingClient
	tries atomic.Int32
	value atomic.Value
}

func (c *rearmClient) ListenConfig(p vo.ConfigParam) error {
	if c.tries.Add(1) == 2 {
		return errors.New("temporary listen failure")
	}
	return c.changeClient.ListenConfig(p)
}

func (c *rearmClient) GetConfig(p vo.ConfigParam) (string, error) {
	if v, ok := c.value.Load().(string); ok {
		return v, nil
	}
	return c.changeClient.GetConfig(p)
}

func TestRetryListenerDuringCatalogOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const initial = `{"a":1}`
		var (
			base   = &changeClient{stubConfigClient: &stubConfigClient{page: catalog(initial)}, current: initial}
			client = &rearmClient{recreatingClient: &recreatingClient{base}}
			source = newWatchTestSource(t, WithClient(client), WithFiles("*.json"))
			cfg    = config.NewConfigurator(config.WithSources(source))
		)
		defer cfg.Close()
		synctest.Wait()
		client.current = ""
		client.page = catalog("")
		source.rescan <- struct{}{}
		synctest.Wait()
		if client.tries.Load() != 2 || cfg.Get("app.a").Int() != 2 {
			t.Fatal("listener registration did not fail as expected")
		}
		client.value.Store(`{"a":3}`)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if client.tries.Load() != 3 || len(source.listening) != 1 || cfg.Get("app.a").Int() != 3 {
			t.Fatal("listener was not retried and reconciled before the next catalog scan")
		}
		time.Sleep(2 * refreshInterval)
		synctest.Wait()
		if client.tries.Load() != 3 || len(source.refreshState.retries) != 0 {
			t.Fatal("successful registration kept retrying")
		}
	})
}

type delayedFileClient struct {
	*stubConfigClient
	blocked string
	release chan struct{}
}

func (c *delayedFileClient) GetConfig(p vo.ConfigParam) (string, error) {
	content := c.getContent
	if p.DataId == c.blocked {
		<-c.release
	}
	return content, nil
}

func TestNewWatcherSkipsOlderRead(t *testing.T) {
	for _, missing := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			var (
				content = "old"
				initial = []*config.Configuration{{FullPath: "app.json", Content: []byte("new")}}
				ctx     = t.Context()
			)
			if missing {
				content = ""
			}
			client := &delayedFileClient{stubConfigClient: &stubConfigClient{getContent: content, page: catalog(content)}, blocked: "app.json", release: make(chan struct{})}
			s := newWatchTestSource(t, WithClient(client), WithFiles("*"))
			defer s.Close()
			if missing {
				ctx = s.WithWatchSnapshot(ctx, initial)
			}
			first, err := s.Watch(ctx)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			active := s.refreshState.active["app.json"]
			client.searchErr = errors.New("list unavailable")
			second, err := s.Watch(s.WithWatchSnapshot(t.Context(), initial))
			synctest.Wait()
			close(client.release)
			synctest.Wait()
			if err != nil || active == nil || active.missing != missing {
				t.Fatal("missing in-flight read", err)
			}
			if changes := second.(*watcher).takePending(); len(changes) != 0 {
				t.Fatal("late result overwrote startup snapshot", changes)
			}
			if !missing && len(first.(*watcher).takePending()) != 1 {
				t.Fatal("existing watcher missed its update")
			}
		})
	}
}

func TestSlowExactReadDoesNotBlockCallbacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			client = &delayedFileClient{stubConfigClient: &stubConfigClient{getContent: "old", page: catalog("old")}, blocked: "exact.json", release: make(chan struct{})}
			s      = newWatchTestSource(t, WithClient(client), WithFiles("exact.json", "a*.json"))
		)
		defer s.Close()
		defer close(client.release)
		w, err := s.Watch(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if s.refreshState.active["exact.json"] == nil {
			t.Fatal("exact read not started")
		}
		w.(*watcher).takePending()
		client.getContent = "new"
		s.onChange("", "", "app.json", "new")
		synctest.Wait()
		changes := w.(*watcher).takePending()
		if len(changes) != 1 || string(changes[0].Content) != "new" {
			t.Fatal("callback blocked by exact read", changes)
		}
	})
}

func TestNewExactWatcherGetsFreshReadAfterJoining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			client = &delayedFileClient{stubConfigClient: &stubConfigClient{getContent: "old"}, blocked: "app.json", release: make(chan struct{})}
			s      = newWatchTestSource(t, WithClient(client), WithFiles("app.json"))
		)
		defer s.Close()
		if _, err := s.Watch(t.Context()); err != nil {
			close(client.release)
			t.Fatal(err)
		}
		synctest.Wait()
		client.getContent = "new"
		ctx := s.WithWatchSnapshot(t.Context(), []*config.Configuration{{FullPath: "app.json", Content: []byte("old")}})
		w, err := s.Watch(ctx)
		synctest.Wait()
		close(client.release)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		changes := w.(*watcher).takePending()
		if len(changes) != 1 || string(changes[0].Content) != "new" {
			t.Fatal("late watcher missed its calibration", changes)
		}
	})
}
