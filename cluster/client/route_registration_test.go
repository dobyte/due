package client

import (
	"strconv"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/packet"
)

func TestClientRoutePublication(t *testing.T) {
	var (
		wg    sync.WaitGroup
		calls int
		f     = newClientFixture(t)
		proxy = f.client.Proxy()
	)
	for i := range 64 {
		wg.Go(func() { proxy.AddRouteHandler(int32(i+1), func(*Context) { calls++ }) })
	}
	wg.Wait()
	proxy.AddRouteHandler(1, func(*Context) { calls *= 2 })
	f.start(t)
	snapshot := f.client.routes.Load().(map[int32][]RouteHandler)
	if len(snapshot) != 64 || len(snapshot[1]) != 2 {
		t.Fatal("missing handlers")
	}
	f.client.conns.Store(f.conn, newConn(f.client, f.conn))
	buf, err := packet.PackMessage(1, 7, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.network.receive(f.conn, buf)
	if calls != 2 {
		t.Fatalf("handler order changed: got %d", calls)
	}

	f.client.Close()
	f.client.Destroy()
	// An in-flight receive may still be using this snapshot.
	proxy.AddRouteHandler(65, func(*Context) {})
	proxy.AddRouteHandler(1, func(*Context) {})
	if len(snapshot) != 64 || len(snapshot[1]) != 2 {
		t.Fatal("published snapshot changed")
	}
	current := f.client.routes.Load().(map[int32][]RouteHandler)
	if len(current) != 65 || len(current[1]) != 3 {
		t.Fatal("registration after shutdown lost")
	}
}

func BenchmarkClientRouteRegistration(b *testing.B) {
	for _, count := range []int{100, 1000} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				c := NewClient()
				for i := range count {
					c.Proxy().AddRouteHandler(int32(i+1), func(*Context) {})
				}
				c.cancel()
			}
		})
	}
}
