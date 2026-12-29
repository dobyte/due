package nacos

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/config"
	"github.com/dobyte/due/v2/errors"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/cache"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/util"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

type snapshotStub struct {
	*stubConfigClient
	exports int
}

func (c *snapshotStub) Export(string) (map[string]string, error) {
	c.exports++
	return map[string]string{"app.json": "old"}, nil
}

func TestExportDigestAndKMS(t *testing.T) {
	var (
		c = &snapshotStub{stubConfigClient: &stubConfigClient{page: &model.ConfigPage{
			TotalCount: 1, PagesAvailable: 1, PageNumber: 1, PageItems: []model.ConfigItem{{DataId: "app.json", Md5: util.Md5("fetched")}},
		}}}
		s = &Source{opts: &options{client: c, files: []string{"*"}}, patternMode: true}
	)
	for range 2 {
		configs, err := s.Load(t.Context())
		if err != nil || string(configs[0].Content) != "fetched" {
			t.Fatal(configs, err)
		}
	}
	if c.getCalls.Load() != 1 {
		t.Fatal("mismatching export was not refetched and cached")
	}
	c.page.PageItems[0].Md5 = util.Md5("other")
	if _, e := s.Load(t.Context()); e == nil {
		t.Fatal("accepted mismatching GetConfig")
	}
	if s.cache["app.json"].content != "fetched" {
		t.Fatal("replaced last good cache")
	}
	s.cache = nil
	s.opts.openKMS = true
	c.page.PageItems[0].Content = "ciphertext"
	configs, err := s.Load(t.Context())
	if err != nil || string(configs[0].Content) != "fetched" || c.exports != 1 || !s.cacheIsEmpty() {
		t.Fatal(configs, err, c.exports)
	}
}

func TestSnapshotPolicy(t *testing.T) {
	var (
		stub   = &stubConfigClient{}
		source = newWatchTestSource(t, WithGroupName(""), WithClient(stub), WithCacheDir(t.TempDir()), WithFiles("*"))
		opts   = *source.opts
		o      = &opts
		dir    = filepath.Join(o.cacheDir, "config")
		key    = util.GetConfigCacheKey("a.json", defaultGroupName, o.namespaceId)
	)
	defer source.Close()
	if o.groupName != defaultGroupName {
		t.Fatalf("empty group resolved to %q", o.groupName)
	}
	if !newClientConfig(o).DisableUseSnapShot {
		t.Fatal("snapshot fallback enabled by default")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cache.GetConfigFailOverContentFileName(key, dir), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &Source{opts: o, builtin: true}
	if _, err := s.Load(t.Context(), "a.json"); err == nil || stub.getCalls.Load() != 0 {
		t.Fatal("strict read accepted failover")
	}
	WithAllowSnapshot(true)(o)
	if newClientConfig(o).DisableUseSnapShot {
		t.Fatal("snapshot option ignored")
	}
	if _, err := s.Load(t.Context(), "a.json"); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogScopeMismatchKeepsSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const old = `{"value":"old"}`
		var (
			page   = catalog(old)
			client = &changeClient{stubConfigClient: &stubConfigClient{page: page}, current: old}
		)
		page.PageItems[0].Group = "game"
		page.PageItems[0].Tenant = "prod"
		s := newWatchTestSource(t, WithClient(client), WithGroupName("game"), WithNamespaceId("prod"), WithFiles("*.json"))
		cfg := config.NewConfigurator(config.WithSources(s))
		defer cfg.Close()
		synctest.Wait()
		for _, scope := range []struct{ group, tenant string }{
			{"other", "prod"}, {"game", "dev"}, {"game", ""}, {"", "prod"},
		} {
			client.page = &model.ConfigPage{PageNumber: 1, PagesAvailable: 1, TotalCount: 1,
				PageItems: []model.ConfigItem{{DataId: "foreign.json", Group: scope.group, Tenant: scope.tenant, Content: old}}}
			if items, err := cfg.Load(t.Context(), Name); err == nil || len(items) != 0 {
				t.Fatalf("accepted out-of-scope page %+v", scope)
			}
			s.rescan <- struct{}{}
			synctest.Wait()
			if client.canceled != 0 || cfg.Has("foreign") || cfg.Get("app.value").String() != "old" || s.cache["app.json"].content != old {
				t.Fatalf("out-of-scope page changed cache or listeners: %+v", scope)
			}
		}
	})
}

func TestPublicNamespaceAliases(t *testing.T) {
	for _, pair := range [][2]string{{"", "public"}, {"public", ""}} {
		page := catalog("fetched")
		page.PageItems[0].Tenant = pair[1]
		page.PageItems[0].Group = defaultGroupName
		s := &Source{
			opts:        &options{client: &stubConfigClient{page: page}, namespaceId: pair[0], files: []string{"*"}},
			patternMode: true,
		}
		if got, err := s.Load(t.Context()); err != nil || len(got) != 1 {
			t.Fatalf("public namespace %q: %v, %v", pair, got, err)
		}
	}
}

func TestV3ScopeMismatchRejectsWholePage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, configExportPath) {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"totalCount":2,"pageNumber":1,"pagesAvailable":1,"pageItems":[
			{"dataId":"a.json","groupName":"game","namespaceId":"prod"},
			{"dataId":"b.json","groupName":"game","namespaceId":"dev"}
		]}}`))
	}))
	defer server.Close()
	var (
		stub   = &stubConfigClient{}
		client = NewListConfigClient(stub, WithUrls(server.URL), WithNamespaceId("prod"), WithFiles("*"))
		s      = newWatchTestSource(t, WithClient(client), WithGroupName("game"), WithNamespaceId("prod"), WithFiles("*"))
	)
	defer s.Close()
	if got, err := s.Load(t.Context()); err == nil || len(got) > 0 {
		t.Fatalf("accepted mixed v3 scope: %v, %v", got, err)
	}
	if stub.getCalls.Load() != 0 || stub.listenCalls.Load() != 0 {
		t.Fatal("partially applied a rejected v3 page")
	}
}

type changeClient struct {
	*stubConfigClient
	current  string
	listener vo.Listener
	canceled int
	closed   bool
}

func (c *changeClient) ListenConfig(p vo.ConfigParam) error {
	c.listener = p.OnChange
	return nil
}
func (c *changeClient) CancelListenConfig(vo.ConfigParam) error  { c.canceled++; return nil }
func (c *changeClient) CloseClient()                             { c.closed = true }
func (c *changeClient) GetConfig(vo.ConfigParam) (string, error) { return c.current, nil }
func (c *changeClient) PublishConfig(p vo.ConfigParam) (bool, error) {
	c.current = p.Content
	return true, nil
}

func TestReconcileStartupDelayedCallbackAndDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			c = &changeClient{stubConfigClient: &stubConfigClient{}, current: "old"}
			s = NewSource(WithClient(c), WithFiles("app.json"), WithMode(config.ReadWrite)).(*Source)
		)
		if _, err := s.Load(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		c.current = "between"
		c.listener("", "", "app.json", "between")
		synctest.Wait()
		w, err := s.Watch(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		check := func(want string, deleted bool) {
			t.Helper()
			vals, err := w.Next()
			if err != nil || len(vals) != 1 || string(vals[0].Content) != want || vals[0].Deleted != deleted {
				t.Fatal(vals, err)
			}
		}
		check("between", false)
		synctest.Wait()
		if err := s.Store(t.Context(), "app.json", []byte("new")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		c.listener("", "", "app.json", "old")
		synctest.Wait()
		check("new", false)
		c.current = ""
		c.listener("", "", "app.json", "")
		check("", true)
		if err := s.Close(); err != nil || c.closed || c.canceled != 1 {
			t.Fatal(err, c.closed, c.canceled)
		}
	})
}

func TestWriteOnlyNoReadOrListen(t *testing.T) {
	var (
		c = &stubConfigClient{}
		s = NewSource(WithClient(c), WithMode(config.WriteOnly), WithFiles("*"))
	)
	defer s.Close()
	if _, err := s.Load(t.Context()); !errors.Is(err, errors.ErrNoOperationPermission) {
		t.Fatal(err)
	}
	if _, err := s.Watch(t.Context()); !errors.Is(err, errors.ErrNoOperationPermission) {
		t.Fatal(err)
	}
	if err := s.Store(t.Context(), "a.json", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if c.getCalls.Load()+c.calls.Load()+c.listenCalls.Load() != 0 {
		t.Fatal("write-only source performed reads")
	}
}

func TestIncompleteCatalogKeepsLastState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			c    = &changeClient{stubConfigClient: &stubConfigClient{}, current: `{"value":"old"}`}
			item = model.ConfigItem{DataId: "app.json", Md5: util.Md5(c.current)}
		)
		c.page = &model.ConfigPage{PageNumber: 1, PagesAvailable: 1, TotalCount: 1, PageItems: []model.ConfigItem{item}}
		s := NewSource(WithClient(c), WithFiles("*")).(*Source)
		cfg := config.NewConfigurator(config.WithSources(s))
		defer cfg.Close()
		synctest.Wait()
		if !cfg.Has("app") {
			t.Fatal("initial config missing")
		}
		c.page = &model.ConfigPage{PageNumber: 1, PagesAvailable: 2, TotalCount: 2, PageItems: []model.ConfigItem{{DataId: "other.json"}}}
		if _, err := s.Load(t.Context()); err == nil {
			t.Fatal("repeated page accepted")
		}
		s.rescan <- struct{}{}
		synctest.Wait()
		if c.canceled != 0 || !cfg.Has("app") || s.cache["app.json"].content != c.current {
			t.Fatal("partial scan changed last good state")
		}
		c.page = &model.ConfigPage{PageNumber: 1}
		if _, err := s.Load(t.Context()); err == nil {
			t.Fatal("accepted a missing pageItems field")
		}
		c.page = catalog("")
		s.rescan <- struct{}{}
		synctest.Wait()
		if c.canceled != 0 || !cfg.Has("app") {
			t.Fatal("removed a file still present on direct read")
		}
		c.current = ""
		s.rescan <- struct{}{}
		synctest.Wait()
		if c.canceled != 1 || cfg.Has("app") {
			t.Fatal("confirmed deletion was not applied")
		}
	})
}

func TestIndependentExportCooldown(t *testing.T) {
	var (
		exports atomic.Int32
		lists   atomic.Int32
		server  = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, configExportPath) {
				exports.Add(1)
				http.NotFound(w, r)
				return
			}
			lists.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"pageNumber":1,"pageItems":[]}}`))
		}))
	)
	defer server.Close()
	c := NewListConfigClient(&stubConfigClient{}, WithUrls(server.URL)).(*listClient)
	_, _ = c.Export("group")
	_, _ = c.Export("group")
	_, _ = c.SearchConfig(vo.SearchConfigParam{Search: "blur"})
	if lists.Load() != 1 || exports.Load() != 1 {
		t.Fatal(lists.Load(), exports.Load())
	}
	c.exportRetryAt.Store(time.Now().Add(-time.Second).UnixNano())
	_, _ = c.Export("group")
	if exports.Load() != 2 {
		t.Fatal("export did not retry")
	}
}

func TestExportSizeLimit(t *testing.T) {
	if _, err := readLimited(strings.NewReader("abcd"), 3); err == nil {
		t.Fatal("oversized body accepted")
	}
	data := makeExportZip("group", map[string]string{"big": strings.Repeat("x", maxEntryBytes+1)})
	if _, err := parseExport(data, "group"); err == nil {
		t.Fatal("oversized entry accepted")
	}
}

func TestInitialLoadFailureRecoversThroughWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			c   = &changeClient{stubConfigClient: &stubConfigClient{searchErr: errors.New("unavailable")}, current: `{"value":"recovered"}`}
			s   = NewSource(WithClient(c), WithFiles("*")).(*Source)
			cfg = config.NewConfigurator(config.WithSources(s))
		)
		defer cfg.Close()
		synctest.Wait()
		if cfg.Has("app") {
			t.Fatal("failed startup should not publish data")
		}
		c.searchErr = nil
		c.page = &model.ConfigPage{PageNumber: 1, PagesAvailable: 1, TotalCount: 1, PageItems: []model.ConfigItem{{DataId: "app.json", Md5: util.Md5(c.current)}}}
		s.rescan <- struct{}{}
		synctest.Wait()
		if cfg.Get("app.value").String() != "recovered" {
			t.Fatal("missing recovery")
		}
	})
}

func TestPageDriftPreservesLiveFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const content = "{\"val\":\"ok\"}"
		var (
			shift  bool
			client = &stubConfigClient{getContent: content}
		)
		client.searchFunc = func(p vo.SearchConfigParam) (*model.ConfigPage, error) {
			var (
				start = (p.PageNo - 1) * 20
				count = min(20, 21-start)
				page  = &model.ConfigPage{PageNumber: p.PageNo, PagesAvailable: 2, TotalCount: 21}
			)
			// c00 is deleted and c21 added after reading page 1. c20 has
			// moved to the previous page without changing the total.
			if shift && p.PageNo == 2 {
				start++
			}
			for n := range count {
				page.PageItems = append(page.PageItems, model.ConfigItem{Group: p.Group, DataId: fmt.Sprintf("c%02d.json", start+n), Md5: util.Md5(content)})
			}
			return page, nil
		}
		source := newWatchTestSource(t, WithClient(client), WithFiles("*"))
		cfg := config.NewConfigurator(config.WithSources(source))
		defer cfg.Close()
		synctest.Wait()
		if !cfg.Has("c20") {
			t.Fatal("missing initial value")
		}
		shift = true
		source.rescan <- struct{}{}
		synctest.Wait()
		if !cfg.Has("c20") || !cfg.Has("c21") {
			t.Fatal("unstable pages dropped a live configuration")
		}
		if _, ok := source.listening["c20.json"]; !ok {
			t.Fatal("removed live listener")
		}
	})
}

func TestLoginFailureBackoffAndRecovery(t *testing.T) {
	var (
		logins  atomic.Int32
		lists   atomic.Int32
		healthy atomic.Bool
		server  = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, v3LoginPath) {
				logins.Add(1)
				if !healthy.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte("{\"accessToken\":\"token\",\"tokenTtl\":100}"))
				return
			}
			lists.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
		}))
	)
	defer server.Close()
	client := NewListConfigClient(&stubConfigClient{}, WithUrls(server.URL), WithUsername("test")).(*listClient)
	defer client.CloseClient()
	client.invalidateToken()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, _ = client.SearchConfig(vo.SearchConfigParam{Search: "blur", Group: defaultGroupName})
			if _, err := client.Export(defaultGroupName); err == nil {
				t.Error("expected login error")
			}
		})
	}
	wg.Wait()
	if logins.Load() != 1 || lists.Load() != 0 {
		t.Fatalf("logins=%d, unauthorized GETs=%d", logins.Load(), lists.Load())
	}
	healthy.Store(true)
	client.lastFailure = time.Now().Add(-2 * time.Minute)
	if token, err := client.getAccessToken(); err != nil || token != "token" {
		t.Fatalf("recovery %q %v", token, err)
	}
	client.lastRefresh -= 90
	if _, err := client.getAccessToken(); err != nil || logins.Load() != 3 {
		t.Fatalf("ttl refresh: %d, %v", logins.Load(), err)
	}
}

func TestEmptyFileSelection(t *testing.T) {
	var (
		client      = &snapshotStub{stubConfigClient: &stubConfigClient{}}
		ctx, cancel = context.WithCancel(t.Context())
		s           = NewSource(WithMode(config.ReadWrite), WithClient(client), WithContext(ctx))
	)
	defer cancel()
	defer s.Close()
	if got, err := s.Load(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("Load() = %v, %v", got, err)
	}
	if _, err := s.Load(t.Context(), "config.json"); !errors.Is(err, errors.ErrFileNotConfigured) {
		t.Fatalf("explicit Load error = %v", err)
	}
	if err := s.Store(t.Context(), "config.json", []byte("changed")); !errors.Is(err, errors.ErrFileNotConfigured) {
		t.Fatalf("Store error = %v", err)
	}

	watchCtx, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	w, err := s.Watch(watchCtx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := w.Next(); !errors.Is(err, context.Canceled) && !errors.Is(err, errors.ErrWatcherStopped) {
		t.Fatalf("Next error = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if client.exports != 0 || client.calls.Load()+client.getCalls.Load()+client.listenCalls.Load() != 0 {
		t.Fatal("empty selection accessed Nacos")
	}
}
