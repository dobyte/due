package dispatcher

import (
	"sync"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/registry"
)

// newTestServiceEndpoint creates a test service endpoint with the given instance ID, address and
// weight.
func newTestServiceEndpoint(insID, addr string, weight int) *serviceEndpoint {
	return &serviceEndpoint{
		insID:    insID,
		state:    cluster.Work.String(),
		endpoint: endpoint.NewEndpoint("grpc", addr, false),
		weight:   weight,
	}
}

// newWRRTestInstance creates a weighted round-robin test service instance with the given ID,
// address and weight.
func newWRRTestInstance(id, addr string, weight int) *registry.ServiceInstance {
	return &registry.ServiceInstance{
		ID:       id,
		Name:     "node-" + id,
		Kind:     cluster.Node.String(),
		Alias:    "node-" + id,
		State:    cluster.Work.String(),
		Weight:   weight,
		Endpoint: endpoint.NewEndpoint("grpc", addr, false).String(),
		Routes:   []registry.Route{{ID: 1}},
	}
}

func TestBuildSmoothWRSequence(t *testing.T) {
	eps := []*serviceEndpoint{
		newTestServiceEndpoint("xa", "127.0.0.1:8001", 4),
		newTestServiceEndpoint("xb", "127.0.0.1:8002", 2),
		newTestServiceEndpoint("xc", "127.0.0.1:8003", 1),
	}

	seq := newSmoothWR(eps).seq

	if len(seq) != 7 {
		t.Fatalf("expect sequence length 7, got %d", len(seq))
	}

	// The smooth sequence for weights 4:2:1 must be exactly a,b,a,c,a,b,a with no bursty
	// clustering.
	want := []string{"xa", "xb", "xa", "xc", "xa", "xb", "xa"}
	for i, se := range seq {
		if se.insID != want[i] {
			t.Fatalf("sequence mismatch at %d: expect %s, got %s", i, want[i], se.insID)
		}
	}
}

func TestBuildSmoothWRSequenceGCDReduction(t *testing.T) {
	eps := []*serviceEndpoint{
		newTestServiceEndpoint("xa", "127.0.0.1:8001", 100),
		newTestServiceEndpoint("xb", "127.0.0.1:8002", 100),
		newTestServiceEndpoint("xc", "127.0.0.1:8003", 50),
	}

	seq := newSmoothWR(eps).seq

	// 100:100:50 reduces by GCD to 2:2:1, bounding the sequence length to 5.
	if len(seq) != 5 {
		t.Fatalf("expect sequence length 5 after GCD reduction, got %d", len(seq))
	}

	counts := make(map[string]int)
	for _, se := range seq {
		counts[se.insID]++
	}
	if counts["xa"] != 2 || counts["xb"] != 2 || counts["xc"] != 1 {
		t.Fatalf("unexpected distribution: %v", counts)
	}
}

func TestBuildSmoothWRSequenceZeroWeight(t *testing.T) {
	eps := []*serviceEndpoint{
		newTestServiceEndpoint("xa", "127.0.0.1:8001", 0),
		newTestServiceEndpoint("xb", "127.0.0.1:8002", 3),
	}

	seq := newSmoothWR(eps).seq

	// A zero weight falls back to the default weight 1, giving a 1:3 distribution.
	if len(seq) != 4 {
		t.Fatalf("expect sequence length 4, got %d", len(seq))
	}

	counts := make(map[string]int)
	for _, se := range seq {
		counts[se.insID]++
	}
	if counts["xa"] != 1 || counts["xb"] != 3 {
		t.Fatalf("unexpected distribution: %v", counts)
	}
}

func TestWeightedRoundRobinDispatchConcurrent(t *testing.T) {
	d := NewDispatcher(cluster.WeightedRoundRobin)
	d.ReplaceServices(
		newWRRTestInstance("xa", "127.0.0.1:8001", 4),
		newWRRTestInstance("xb", "127.0.0.1:8002", 2),
		newWRRTestInstance("xc", "127.0.0.1:8003", 1),
	)

	route, err := d.FindRoute(1)
	if err != nil {
		t.Fatalf("find route failed: %v", err)
	}

	// The atomic cursor selects each sequence position exactly once, so the distribution must be
	// exact when the total selection count is a multiple of the weight sum.
	const total = 70000

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		counts = make(map[string]int)
	)

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range total / 8 {
				ep, err := route.FindEndpoint()
				if err != nil {
					t.Errorf("find endpoint failed: %v", err)
					return
				}

				mu.Lock()
				counts[ep.Address()]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if counts["127.0.0.1:8001"] != 40000 || counts["127.0.0.1:8002"] != 20000 || counts["127.0.0.1:8003"] != 10000 {
		t.Fatalf("distribution must be exact under concurrency, got %v", counts)
	}
}

func TestWeightedRoundRobinDispatchBusyFallback(t *testing.T) {
	d := NewDispatcher(cluster.WeightedRoundRobin)

	instance := newWRRTestInstance("xa", "127.0.0.1:8001", 5)
	instance.State = cluster.Busy.String()

	d.ReplaceServices(instance)

	route, err := d.FindRoute(1)
	if err != nil {
		t.Fatalf("find route failed: %v", err)
	}

	ep, err := route.FindEndpoint()
	if err != nil {
		t.Fatalf("find endpoint failed: %v", err)
	}

	if ep.Address() != "127.0.0.1:8001" {
		t.Fatalf("expect busy endpoint fallback, got %s", ep.Address())
	}
}

func TestWeightedRoundRobinDispatchEmpty(t *testing.T) {
	d := NewDispatcher(cluster.WeightedRoundRobin)
	d.ReplaceServices()

	if _, err := d.FindRoute(1); err == nil {
		t.Fatal("expect error for missing route")
	}
}

func BenchmarkWeightedRoundRobinDispatch(b *testing.B) {
	d := NewDispatcher(cluster.WeightedRoundRobin)
	d.ReplaceServices(
		newWRRTestInstance("xa", "127.0.0.1:8001", 4),
		newWRRTestInstance("xb", "127.0.0.1:8002", 2),
		newWRRTestInstance("xc", "127.0.0.1:8003", 1),
	)

	route, err := d.FindRoute(1)
	if err != nil {
		b.Fatalf("find route failed: %v", err)
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := route.FindEndpoint(); err != nil {
				b.Error(err)
				return
			}
		}
	})
	b.ReportAllocs()
}

func TestSharedRouteIndexes(t *testing.T) {
	var (
		x       *endpoint.Endpoint
		y       *endpoint.Endpoint
		d       = NewDispatcher(cluster.WeightedRoundRobin)
		a       = newWRRTestInstance("a", "localhost:1", 1)
		b       = newWRRTestInstance("b", "localhost:2", 1)
		busy    = newWRRTestInstance("busy", "localhost:3", 1)
		hang    = newWRRTestInstance("hang", "localhost:4", 1)
		invalid = newWRRTestInstance("invalid", "localhost:5", 1)
	)
	a.Routes = []registry.Route{{ID: 1}, {ID: 2, Internal: true}}
	b.Routes = []registry.Route{{ID: 2}, {ID: 1}}
	busy.Routes, hang.Routes, invalid.Routes = b.Routes, b.Routes, b.Routes
	invalid.Endpoint = "://"
	busy.State, hang.State = cluster.Busy.String(), cluster.Hang.String()
	a.Events = []int{int(cluster.Connect)}
	d.ReplaceServices(invalid, a, b, busy, hang)
	first, err := d.FindRoute(1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := d.FindRoute(2)
	if err != nil {
		t.Fatal(err)
	}
	if first.Internal() || !second.Internal() || second.Group() != a.Alias {
		t.Fatal("lost route metadata")
	}
	if len(first.eps1) != 2 || len(second.eps1) != 2 || len(second.eps2) != 1 || len(first.eps3) != 4 || first.eps3["hang"] == nil {
		t.Fatal("incorrect endpoint state filtering")
	}
	if &first.eps1[0] != &second.eps1[0] || &first.eps2[0] != &second.eps2[0] {
		t.Fatal("expected shared indexes")
	}
	x, _ = first.FindEndpoint()
	y, _ = second.FindEndpoint()
	if x != y || first.wr == second.wr {
		t.Fatal("shared picker state")
	}
	event, err := d.FindEvent(int(cluster.Connect))
	if err != nil {
		t.Fatal(err)
	}
	if id, ep, ok := event.SingleEndpoint(); !ok || id != "a" || ep != x {
		t.Fatal("wrong event membership")
	}
	b.Routes = []registry.Route{{ID: 3}, {ID: 1}}
	d.ReplaceServices(a, b)
	third, err := d.FindRoute(3)
	if err != nil || len(third.eps1) != 1 || third.eps1[0].insID != "b" || len(second.eps1) != 2 {
		t.Fatal("mixed routes or old snapshot changed")
	}
	b.Routes = []registry.Route{{ID: 1}, {ID: 1}}
	d.ReplaceServices(a, b)
	duplicate, err := d.FindRoute(1)
	if err != nil || len(duplicate.eps1) != 3 {
		t.Fatal("duplicate route IDs must use ordinary insertion")
	}
}

func TestDisjointRouteIndexes(t *testing.T) {
	var (
		old     *Route
		d       = NewDispatcher(cluster.RoundRobin)
		invalid = newWRRTestInstance("bad", "localhost:1", 1)
		a       = newWRRTestInstance("a", "localhost:2", 1)
		b       = newWRRTestInstance("b", "localhost:3", 1)
		c       = newWRRTestInstance("c", "localhost:4", 1)
		busy    = newWRRTestInstance("busy", "localhost:5", 1)
		events  = newWRRTestInstance("events", "localhost:6", 1)
		single  = newWRRTestInstance("single", "localhost:7", 1)
		route   = func(id int32) *Route {
			t.Helper()
			r, err := d.FindRoute(id)
			if err != nil {
				t.Fatal(id, err)
			}
			return r
		}
	)
	invalid.Endpoint = "://"
	invalid.Routes = []registry.Route{{ID: 1}, {ID: 2}}
	events.Routes = nil
	events.Events = []int{int(cluster.Connect)}
	single.Routes = []registry.Route{{ID: 0}}
	a.Routes = []registry.Route{{ID: 2, Internal: true}, {ID: 1, Stateful: true}}
	b.Routes = []registry.Route{{ID: 3}, {ID: 4, Authorized: true}, {ID: 5}}
	b.Alias = a.Alias
	c.Routes = []registry.Route{{ID: 1}, {ID: 2}}
	busy.Routes = []registry.Route{{ID: 4}, {ID: 5}, {ID: 3}}
	busy.State = cluster.Busy.String()
	d.ReplaceServices(events, single, invalid, a, b, c, busy)
	if !route(2).Internal() || !route(1).Stateful() || !route(4).Authorized() || route(1).Group() != a.Alias {
		t.Fatal("incorrect metadata")
	}
	if len(route(1).eps1) != 2 || len(route(3).eps1) != 1 || len(route(4).eps2) != 1 || len(route(0).eps3) != 1 {
		t.Fatal("incorrect group membership")
	}
	if &route(1).eps1[0] != &route(2).eps1[0] || &route(3).eps2[0] != &route(5).eps2[0] {
		t.Fatal("missing group index sharing")
	}
	if _, err := route(1).FindEndpoint("b"); err == nil {
		t.Fatal("cross-group endpoint")
	}
	if _, err := route(3).FindEndpoint("busy"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.FindEvent(int(cluster.Connect)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int32{1, 2} {
		for i, want := range []string{"a", "c"} {
			got, err := route(id).FindEndpoint()
			if err != nil || got != route(id).eps3[want].endpoint {
				t.Fatalf("route %d pick %d: %v", id, i, err)
			}
		}
	}
	old = route(2)
	c.Routes = []registry.Route{{ID: 3}, {ID: 1}}
	d.ReplaceServices(a, b, c)
	if len(route(1).eps1) != 2 || len(route(2).eps1) != 1 || len(route(3).eps1) != 2 || len(old.eps1) != 2 {
		t.Fatal("partial overlap corrupted indexes")
	}
}

func TestDisjointRouteSetsFallback(t *testing.T) {
	for _, ids := range [][]int32{{1}, {1, 2, 3}, {1, 3}, {3, 1}, {1, 1}, {3, 3}} {
		var (
			a = &registry.ServiceInstance{Routes: []registry.Route{{ID: 1}, {ID: 2}}}
			b = &registry.ServiceInstance{}
		)
		for _, id := range ids {
			b.Routes = append(b.Routes, registry.Route{ID: id})
		}
		if uniform, groups := routeLayout([]*registry.ServiceInstance{a, b}); uniform || groups != nil {
			t.Fatalf("unexpected grouping for %v", ids)
		}
	}
}

func TestSingleAvailableEndpoint(t *testing.T) {
	for _, strategy := range []cluster.Dispatch{cluster.Random, cluster.RoundRobin, cluster.WeightedRoundRobin} {
		var (
			d    = NewDispatcher(strategy)
			work = newWRRTestInstance("work", "localhost:1", 1)
			busy = newWRRTestInstance("busy", "localhost:2", 1)
		)
		busy.State = cluster.Busy.String()
		for _, state := range []string{cluster.Work.String(), cluster.Hang.String()} {
			work.State = state
			d.ReplaceServices(work, busy)
			r, _ := d.FindRoute(1)
			want := "work"
			if state == cluster.Hang.String() {
				want = "busy"
			}
			if ep, err := r.FindEndpoint(); err != nil || ep != r.eps3[want].endpoint || r.counter.Load() != 0 {
				t.Fatal(strategy, state, err)
			}
			if ep, err := r.FindEndpoint("work"); err != nil || ep != r.eps3["work"].endpoint {
				t.Fatal("direct lookup changed", err)
			}
		}
	}
}
