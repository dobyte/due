package client

import (
	"context"
	"hash/maphash"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/resolver"
)

func TestCallPathsAndOptions(t *testing.T) {
	var (
		path        string
		wantOptions int
	)
	cc, err := grpc.NewClient("passthrough:///test", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithUnaryInterceptor(func(_ context.Context, method string, _, _ any, _ *grpc.ClientConn, _ grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			path = method
			if len(opts) != wantOptions {
				t.Fatalf("unexpected options %v", opts)
			}
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer cc.Close()
	for _, tc := range []struct{ service, method, want string }{
		{"svc", "call", "/svc/call"}, {"svc", "", "/svc"}, {"", "call", "/call"}, {"", "", ""},
	} {
		for _, options := range []struct {
			args  []any
			count int
		}{
			{nil, 0},
			{[]any{"ignore"}, 0},
			{[]any{grpc.WaitForReady(true)}, 1},
			{[]any{grpc.WaitForReady(true), "ignore"}, 1},
			{[]any{grpc.WaitForReady(false), nil, grpc.MaxCallRecvMsgSize(10)}, 2},
		} {
			wantOptions = options.count
			if err := NewClient(cc).Call(t.Context(), tc.service, tc.method, nil, nil, options.args...); err != nil || path != tc.want {
				t.Fatalf("got %q, %v", path, err)
			}
		}
	}
}

type benchmarkConn struct {
	resolver.ClientConn
	calls int
}

func (cc *benchmarkConn) UpdateState(resolver.State) error {
	cc.calls++
	return nil
}

func BenchmarkSnapshot(b *testing.B) {
	const n = 256
	var (
		list = make([]*registry.ServiceInstance, n)
		cc   = &benchmarkConn{}
	)
	builder, err := NewBuilder(b.Context(), &Options{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { builder.Close() })
	for i := range n {
		name := "svc" + strconv.Itoa(i)
		list[i] = &registry.ServiceInstance{ID: name, State: cluster.Work.String(), Services: []string{name, "common", "common2", "common3"}, Weight: 1, Endpoint: "grpc://127.0.0.1:" + strconv.Itoa(10001+i) + "?is_secure=false"}
		for _, r := range builder.resolvers {
			watch, err := r.Build(resolver.Target{URL: url.URL{Scheme: r.Scheme(), Host: name}}, cc, resolver.BuildOptions{})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(watch.Close)
		}
	}
	builder.updateInstances(list)
	for _, mode := range []string{"Unchanged", "OneWeight"} {
		b.Run(mode, func(b *testing.B) {
			cc.calls = 0
			for b.Loop() {
				if mode == "OneWeight" {
					list[0].Weight = 3 - list[0].Weight
				}
				builder.updateInstances(list)
			}
			b.ReportMetric(float64(cc.calls)/float64(b.N), "callbacks/op")
		})
	}
}

func TestMethodCacheConcurrentCollisions(t *testing.T) {
	var (
		wg    sync.WaitGroup
		cache = methodCache{seed: maphash.MakeSeed()}
	)
	for i := range 8 {
		wg.Go(func() {
			for j := range 512 {
				var (
					service = "svc/" + strconv.Itoa(i)
					method  = "m/" + strconv.Itoa(j)
				)
				if got := cache.fullMethod(service, method); got != "/"+service+"/"+method {
					t.Errorf("incorrect path %q", got)
					return
				}
			}
		})
	}
	wg.Wait()
	long := strings.Repeat("s", 511)
	if got := cache.fullMethod(long, "x"); got != "/"+long+"/x" {
		t.Fatal("truncated method")
	}
	for i := range cache.slots {
		if hit := cache.slots[i].entry.Load(); hit != nil && len(hit.path) > 512 {
			t.Fatal("retained oversized path")
		}
	}
}

func TestCachedAliasReplacesShutdown(t *testing.T) {
	b, err := NewBuilder(t.Context(), &Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	const base = "direct://127.0.0.1:8011"
	cc, err := b.Build(base)
	if err != nil {
		t.Fatal(err)
	}
	if alias, err := b.Build(base + "/"); err != nil || alias != cc {
		t.Fatal("alias cache miss", err)
	}
	if err := cc.Close(); err != nil {
		t.Fatal(err)
	}
	fresh, err := b.Build(base + "?v=1")
	if err != nil || fresh == cc {
		t.Fatal("returned shutdown connection", err)
	}
	if again, err := b.Build(base); err != nil || fresh != again {
		t.Fatal("replacement not shared", err)
	}
}
