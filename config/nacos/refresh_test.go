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
			source   = newWatchTestSource(t, WithClient(client))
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
