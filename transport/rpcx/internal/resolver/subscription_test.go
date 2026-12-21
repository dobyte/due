package resolver_test

import (
	"net/url"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/dobyte/due/transport/rpcx/v2/internal/resolver"
	"github.com/dobyte/due/transport/rpcx/v2/internal/resolver/direct"
	"github.com/dobyte/due/transport/rpcx/v2/internal/resolver/discovery"
	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	cli "github.com/smallnest/rpcx/client"
)

func instances(addresses ...string) []*registry.ServiceInstance {
	list := make([]*registry.ServiceInstance, 0, len(addresses))
	for _, addr := range addresses {
		list = append(list, &registry.ServiceInstance{
			ID: "reward", State: cluster.Work.String(), Services: []string{"reward"},
			Endpoint: "rpcx://" + addr,
		})
	}
	return list
}

func subscribe(t *testing.T, b resolver.Builder) cli.ServiceDiscovery {
	t.Helper()
	d, err := b.Build(&url.URL{Scheme: b.Scheme(), Host: "reward"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	return d
}

func latest(t *testing.T, ch chan []*cli.KVPair) []*cli.KVPair {
	t.Helper()
	select {
	case pairs, ok := <-ch:
		if !ok {
			t.Fatal("watch closed")
		}
		return pairs
	default:
		t.Fatal("no snapshot")
		return nil
	}
}

func TestWatchReplaysLatestSnapshot(t *testing.T) {
	for _, b := range []resolver.Builder{direct.NewBuilder(), discovery.NewBuilder()} {
		t.Run(b.Scheme(), func(t *testing.T) {
			defer b.Close()
			b.UpdateStates(instances("a:1"))
			d := subscribe(t, b)
			if got := d.GetServices(); len(got) != 1 || got[0].Key != "tcp@a:1" {
				t.Fatal(got)
			}
			// RPCX calls GetServices before WatchService.
			b.UpdateStates(instances("b:2"))
			if got := latest(t, d.WatchService()); len(got) != 1 || got[0].Key != "tcp@b:2" {
				t.Fatal("missed change between initial read and watch")
			}
		})
	}
}

func TestSlowSubscriberReceivesLatestSnapshot(t *testing.T) {
	for _, b := range []resolver.Builder{direct.NewBuilder(), discovery.NewBuilder()} {
		t.Run(b.Scheme(), func(t *testing.T) {
			defer b.Close()
			b.UpdateStates(instances("a:1"))
			ch := subscribe(t, b).WatchService()
			subscribe(t, b).Close()
			for range 100 {
				b.UpdateStates(instances("c:3"))
			}
			b.UpdateStates(nil)
			if got := latest(t, ch); len(got) != 0 || len(ch) != 0 {
				t.Fatalf("slow subscriber missed removal: %v pending=%d", got, len(ch))
			}
			b.UpdateStates(instances("d:4"))
			if got := latest(t, ch); len(got) != 1 || got[0].Key != "tcp@d:4" {
				t.Fatal("missed recovery")
			}
		})
	}
}

func TestIndependentSnapshots(t *testing.T) {
	for _, b := range []resolver.Builder{direct.NewBuilder(), discovery.NewBuilder()} {
		t.Run(b.Scheme(), func(t *testing.T) {
			defer b.Close()
			b.UpdateStates(instances("b:2", "a:1"))
			var (
				first   []*cli.KVPair
				d       = subscribe(t, b)
				one     = d.WatchService()
				two     = d.WatchService()
				initial = d.GetServices()
			)
			initial[0], initial[1] = initial[1], initial[0]
			initial[0].Key = "modified"
			if got := d.GetServices(); got[0].Key != "tcp@b:2" || got[1].Key != "tcp@a:1" {
				t.Fatal("shared initial read")
			}
			b.UpdateStates(instances("d:4", "c:3"))
			first = latest(t, one)
			first[0], first[1] = first[1], first[0]
			first[0].Key = "modified"
			for _, got := range [][]*cli.KVPair{latest(t, two), d.GetServices()} {
				if got[0].Key != "tcp@d:4" || got[1].Key != "tcp@c:3" {
					t.Fatal("shared update")
				}
			}
		})
	}
}

func TestDelayedUpdateCannotRevertNewerSnapshot(t *testing.T) {
	b := discovery.NewBuilder()
	defer b.Close()
	b.UpdateStates(instances("a:1"))
	var (
		d  = subscribe(t, b)
		ch = d.WatchService()
	)
	// Simulate an update overtaking a slow filter. This also verifies that
	// the filter runs outside both the directory and subscription locks.
	d.SetFilter(func(pair *cli.KVPair) bool {
		if pair.Key == "tcp@b:2" {
			b.UpdateStates(instances("c:3"))
		}
		return true
	})
	b.UpdateStates(instances("b:2"))
	for _, got := range [][]*cli.KVPair{latest(t, ch), d.GetServices()} {
		if len(got) != 1 || got[0].Key != "tcp@c:3" {
			t.Fatalf("late update replaced the latest snapshot: %v", got)
		}
	}
}

func TestRPCXConcurrentSort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := discovery.NewBuilder()
		defer b.Close()
		b.UpdateStates(instances("a:1"))
		d, err := b.Build(&url.URL{Host: "reward"})
		if err != nil {
			t.Fatal(err)
		}
		var (
			one = cli.NewXClient("reward", cli.Failfast, cli.RoundRobin, d, cli.DefaultOption)
			two = cli.NewXClient("reward", cli.Failfast, cli.RoundRobin, d, cli.DefaultOption)
		)
		b.UpdateStates(instances("b:2", "a:1"))
		synctest.Wait()
		one.Close()
		two.Close()
		synctest.Wait()
	})
}

func TestWatchConcurrentClose(t *testing.T) {
	for _, b := range []resolver.Builder{direct.NewBuilder(), discovery.NewBuilder()} {
		t.Run(b.Scheme(), func(t *testing.T) {
			b.UpdateStates(instances("a:1"))
			var (
				wg      sync.WaitGroup
				d       = subscribe(t, b)
				removed = d.WatchService()
				stopped = d.WatchService()
			)
			for range 12 {
				b.UpdateStates(instances("b:2"))
			}
			wg.Go(func() {
				for range 100 {
					b.UpdateStates(instances("c:3"))
				}
			})
			wg.Go(func() { d.RemoveWatcher(removed) })
			wg.Go(func() { d.Close() })
			wg.Go(func() { _ = b.Close() })
			wg.Wait()
			for _, ch := range []chan []*cli.KVPair{removed, stopped, d.WatchService()} {
				for range ch {
				}
			}
		})
	}
}

func TestMixedProtocols(t *testing.T) {
	for _, b := range []resolver.Builder{direct.NewBuilder(), discovery.NewBuilder()} {
		t.Run(b.Scheme(), func(t *testing.T) {
			b.UpdateStates([]*registry.ServiceInstance{
				{ID: "reward", State: "work", Endpoint: "grpc://127.0.0.1:9001", Services: []string{"reward"}},
				{ID: "compatible", State: "busy", Endpoint: "rpcx://127.0.0.1:9002", Services: []string{"reward"}},
			})
			defer b.Close()
			if b.Scheme() == "direct" {
				if _, err := b.Build(&url.URL{Scheme: b.Scheme(), Host: "reward"}); !errors.Is(err, errors.ErrNotFoundServiceAddress) {
					t.Fatalf("wrong transport: %v", err)
				}
				return
			}
			pairs := subscribe(t, b).GetServices()
			if len(pairs) != 1 || pairs[0].Key != "tcp@127.0.0.1:9002" {
				t.Fatalf("unexpected addresses: %v", pairs)
			}
		})
	}
}
