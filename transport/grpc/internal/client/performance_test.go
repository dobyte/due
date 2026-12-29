package client

import (
	"context"
	"hash/maphash"
	"net/url"
	"reflect"
	"slices"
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
	for _, mode := range []string{"Unchanged", "OneWeight", "Swap", "Reverse"} {
		b.Run(mode, func(b *testing.B) {
			cc.calls = 0
			for b.Loop() {
				switch mode {
				case "OneWeight":
					list[0].Weight = 3 - list[0].Weight
				case "Swap":
					list[0], list[1] = list[1], list[0]
				case "Reverse":
					slices.Reverse(list)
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
	for _, suffix := range []string{"/", "?version=1", "?a=b&c=d", "?a=%23", "?v=1#fragment"} {
		if alias, err := b.Build(base + suffix); err != nil || alias != cc {
			t.Fatalf("alias %q cache miss: %v", suffix, err)
		}
	}
	for _, target := range []string{base + "?v=\n", base + "?v=1#%zz", base + "/path?v=1", "direct://127.0.0.1:65536?v=1"} {
		if got := b.cacheTarget(target); got != target {
			t.Fatalf("invalid target %q normalized to %q", target, got)
		}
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

func BenchmarkSnapshotInstanceLimit(b *testing.B) {
	for _, tc := range []struct {
		name      string
		n, weight int
	}{
		{"4096", 4096, 1},
		{"4097", 4097, 1},
		{"8192", 8192, 1},
		{"8192Weight100", 8192, 100},
		{"ResizeMiddle", 4096, 1},
		{"EmptyAndRecover", 4096, 1},
		{"SingleWeight", 4096, 1},
		{"SingleAddress", 4096, 1},
	} {
		b.Run(tc.name, func(b *testing.B) {
			builder, err := NewBuilder(b.Context(), &Options{})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { builder.Close() })
			list := make([]*registry.ServiceInstance, tc.n)
			for i := range list {
				name := "svc" + strconv.Itoa(i)
				list[i] = &registry.ServiceInstance{ID: name, State: cluster.Work.String(), Services: []string{name}, Weight: tc.weight, Endpoint: "grpc://127.0.0.1:" + strconv.Itoa(10001+i) + "?is_secure=false"}
			}
			builder.updateInstances(list)
			next := list
			switch tc.name {
			case "ResizeMiddle":
				next = slices.Delete(slices.Clone(list), tc.n/2, tc.n/2+1)
			case "EmptyAndRecover":
				next = nil
			case "SingleWeight", "SingleAddress":
				next = slices.Clone(list)
				item := *next[tc.n/2]
				if tc.name == "SingleWeight" {
					item.Weight++
				} else {
					item.Endpoint = "grpc://127.0.0.1:9000"
				}
				next[tc.n/2] = &item
			}
			b.ReportAllocs()
			for b.Loop() {
				list, next = next, list
				builder.updateInstances(list)
			}
		})
	}
}

func BenchmarkSnapshotFieldChanges(b *testing.B) {
	for _, mode := range []string{"State", "Weight"} {
		b.Run(mode, func(b *testing.B) {
			var (
				builder, err = NewBuilder(b.Context(), &Options{})
				list         = make([]*registry.ServiceInstance, 1024)
				state        = cluster.Busy.String()
				other        = cluster.Work.String()
			)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { builder.Close() })
			for i := range list {
				list[i] = &registry.ServiceInstance{
					ID: strconv.Itoa(i), Services: []string{"shared"}, State: other, Weight: 1,
					Endpoint: "grpc://127.0.0.1:" + strconv.Itoa(10001+i),
				}
			}
			builder.updateInstances(list)
			b.ReportAllocs()
			for b.Loop() {
				if mode == "Weight" {
					for _, s := range list {
						s.Weight = 3 - s.Weight
					}
				} else {
					for _, s := range list {
						s.State = state
					}
					state, other = other, state
				}
				builder.updateInstances(list)
			}
		})
	}
}

func TestSameInstances(t *testing.T) {
	var (
		empty   = []*registry.ServiceInstance{}
		zero    = []*registry.ServiceInstance{{}}
		changes = []registry.ServiceInstance{
			{ID: "a"}, {Name: "mesh"}, {Kind: "mesh"}, {Alias: "west"}, {State: "work"},
			{Events: []int{}}, {Routes: []registry.Route{}}, {Services: []string{}},
			{Endpoint: "grpc://a:1"}, {Weight: 1}, {Metadata: map[string]string{}},
		}
	)
	// Force review of the comparison when the registry schema grows.
	if reflect.TypeFor[registry.ServiceInstance]().NumField() != len(changes) {
		t.Fatal("check comparison coverage for new registry fields")
	}
	if sameInstances(nil, empty) || sameInstances(zero, empty) || sameInstances(zero, []*registry.ServiceInstance{nil}) {
		t.Fatal("nil and empty snapshots or rows must remain distinct")
	}
	for i := range changes {
		if sameInstances(zero, []*registry.ServiceInstance{&changes[i]}) {
			t.Fatalf("missed field change %d", i)
		}
	}
	fresh := func() []*registry.ServiceInstance {
		return []*registry.ServiceInstance{nil, {
			ID: "a", Events: []int{1}, Routes: []registry.Route{{ID: 2}},
			Services: []string{"foo", "bar"}, Metadata: map[string]string{"zone": "west"},
		}}
	}
	a, b := fresh(), fresh()
	if !sameInstances(a, b) {
		t.Fatal("independent equal snapshots differ")
	}
	for _, change := range []func(*registry.ServiceInstance){
		func(x *registry.ServiceInstance) { x.Events[0]++ },
		func(x *registry.ServiceInstance) { x.Routes[0].Authorized = true },
		func(x *registry.ServiceInstance) { slices.Reverse(x.Services) },
		func(x *registry.ServiceInstance) { x.Metadata["zone"] = "east" },
	} {
		b = fresh()
		change(b[1])
		if sameInstances(a, b) {
			t.Fatal("missed nested change")
		}
	}
}

func BenchmarkInitialComparison(b *testing.B) {
	makeList := func() []*registry.ServiceInstance {
		list := make([]*registry.ServiceInstance, 4096)
		for i := range list {
			name := "svc" + strconv.Itoa(i)
			list[i] = &registry.ServiceInstance{ID: name, Name: "mesh", State: "work", Services: []string{"common", name}, Endpoint: "grpc://127.0.0.1:" + strconv.Itoa(10000+i)}
		}
		return list
	}
	a, c := makeList(), makeList()
	b.ReportAllocs()
	for b.Loop() {
		if !sameInstances(a, c) {
			b.Fatal("unexpected snapshot mismatch")
		}
	}
}
