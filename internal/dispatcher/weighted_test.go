package dispatcher

import (
	"math"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/registry"
)

func TestWeightedRoundRobinPeriods(t *testing.T) {
	for _, tt := range []struct {
		a, b   int
		period int
	}{
		{0, -1, 2}, {math.MaxInt, math.MaxInt, 2},
		{513, 511, maxWRPeriod}, {513, 512, 0}, {math.MaxInt, math.MaxInt - 1, 0},
	} {
		var (
			a = newTestServiceEndpoint("a", "localhost:1", tt.a)
			b = newTestServiceEndpoint("b", "localhost:2", tt.b)
			r = Route{eps1: []*serviceEndpoint{a, b}}
		)
		// For two endpoints, round cumulative traffic to the nearest integer, ties to a.
		for i := 1; i <= 2050; i++ {
			ep, err := r.weightedRoundRobinDispatch()
			if err != nil {
				t.Fatal(err)
			}
			if len(r.wr.seq) != tt.period {
				t.Fatalf("weights %d,%d: table length %d", tt.a, tt.b, len(r.wr.seq))
			}
			wantA := i%2 == 1
			if tt.a == 513 {
				sum := tt.a + tt.b
				wantA = (i*tt.a+sum/2)/sum != ((i-1)*tt.a+sum/2)/sum
			}
			if (ep == a.endpoint) != wantA {
				t.Fatalf("weights %d,%d: wrong endpoint at %d", tt.a, tt.b, i)
			}
		}
	}
}

// Compare every pick to the original smooth algorithm, including ties and period resets.
func TestWeightedRoundRobinLongSequence(t *testing.T) {
	for _, tt := range []struct {
		name    string
		weights []int
		picks   int
	}{
		{"pair-even-ties", []int{257, 769}, 3080},
		{"pair-fallback", []int{-2, 1024}, 4100},
		{"pair-reversed", []int{9909, 3000}, 8607},
		{"pair-large", []int{2147483647, 2147483646}, 5000},
		{"adjacent", []int{500, 501, 501, 500, 501}, 7600},
		{"adjacent-gcd", []int{3003, 3000, 3000, 3003, 3000}, 15016},
		{"uneven", []int{400, 601, 602, 400, 601}, 8000},
		{"many-levels", []int{3001, 8003, 4096, 1, 12, 4096, 3001}, 46000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				total   int64
				eps     = make([]*serviceEndpoint, len(tt.weights))
				current = make([]int64, len(eps))
				r       = Route{eps1: eps}
			)
			for i, w := range tt.weights {
				eps[i] = newTestServiceEndpoint(strconv.Itoa(i), "localhost:1", w)
				total += int64(max(1, w))
			}
			for step := range tt.picks {
				best := 0
				for i, w := range tt.weights {
					current[i] += int64(max(1, w))
					if current[i] > current[best] {
						best = i
					}
				}
				current[best] -= total
				ep, err := r.weightedRoundRobinDispatch()
				if err != nil || ep != eps[best].endpoint {
					t.Fatalf("pick %d: expected endpoint %d, got %v, err=%v", step, best, ep, err)
				}
			}
		})
	}
}

func TestWeightedRoundRobinCompressedPeriod(t *testing.T) {
	var (
		original []*serviceEndpoint
		eps      = make([]*serviceEndpoint, 16)
		r        = Route{eps2: eps}
	)
	for i := range eps {
		eps[i] = newTestServiceEndpoint(strconv.Itoa(i), "localhost:1", 100000)
	}
	eps[9].weight++
	original = slices.Clone(eps)
	for _, tt := range []struct {
		offset uint64
		want   int
	}{
		{0, 9}, {1, 0}, {9, 8}, {10, 10}, {1599999, 15}, {1600000, 9}, {1600001, 9}, {1600002, 0},
	} {
		r.counter.Store(tt.offset)
		got, err := r.weightedRoundRobinDispatch()
		if err != nil || got != original[tt.want].endpoint {
			t.Fatalf("offset %d: expected %d, got %v, err=%v", tt.offset, tt.want, got, err)
		}
	}
	if !slices.Equal(eps, original) || len(r.wr.seq) != len(eps) || r.wr.weights != nil {
		t.Fatal("expected a single compact round and unchanged endpoint order")
	}
}

func TestWeightedRoundRobinLongConcurrent(t *testing.T) {
	for _, weights := range [][]int{{500, 501, 500, 501}, {1000, 500, 501, 501}} {
		var (
			wg     sync.WaitGroup
			total  int
			counts = make([]atomic.Int64, len(weights))
			eps    = make([]*serviceEndpoint, len(weights))
			r      = Route{eps1: eps}
		)
		for i, w := range weights {
			eps[i] = newTestServiceEndpoint(strconv.Itoa(i), "localhost:1", w)
			total += w
		}
		for range 8 {
			wg.Go(func() {
				for range total {
					ep, err := r.weightedRoundRobinDispatch()
					if err != nil {
						t.Error(err)
						return
					}
					for i, candidate := range eps {
						if ep == candidate.endpoint {
							counts[i].Add(1)
							break
						}
					}
				}
			})
		}
		wg.Wait()
		for i, w := range weights {
			if n := counts[i].Load(); n != int64(8*w) {
				t.Fatalf("weights %v: endpoint %d received %d picks, want %d", weights, i, n, 8*w)
			}
		}
	}
}

func TestWeightedRoundRobinPairConcurrent(t *testing.T) {
	var (
		wg    sync.WaitGroup
		count atomic.Int64
		a     = newTestServiceEndpoint("a", "localhost:1", 1025)
		b     = newTestServiceEndpoint("b", "localhost:2", 1023)
		r     = Route{eps2: []*serviceEndpoint{a, b}}
	)
	for range 8 {
		wg.Go(func() {
			for range 2048 {
				ep, err := r.weightedRoundRobinDispatch()
				if err != nil {
					t.Error(err)
					return
				}
				if ep == a.endpoint {
					count.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if count.Load() != 8*1025 {
		t.Fatalf("wrong distribution: %d", count.Load())
	}
}

func TestReplaceServicesSharesOnlyWithinSnapshot(t *testing.T) {
	var (
		old *serviceEndpoint
		d   = NewDispatcher(cluster.WeightedRoundRobin)
		svc = newWRRTestInstance("a", "localhost:1", 1)
	)
	svc.Routes = append(svc.Routes, registry.Route{ID: 2})
	svc.Events = []int{3}
	d.ReplaceServices(svc)
	first, _ := d.FindRoute(1)
	second, _ := d.FindRoute(2)
	event, _ := d.FindEvent(3)
	old = first.eps3["a"]
	if old == nil || old != second.eps3["a"] || old != event.eps["a"] {
		t.Fatal("duplicate endpoint within snapshot")
	}
	svc.Weight = 2
	d.ReplaceServices(svc)
	fresh, _ := d.FindRoute(1)
	if old == fresh.eps3["a"] || old.weight != 1 || fresh.eps3["a"].weight != 2 {
		t.Fatal("snapshot mutated")
	}
}

func BenchmarkReplaceServicesRoutes(b *testing.B) {
	var (
		d        = NewDispatcher(cluster.Random)
		services = make([]*registry.ServiceInstance, 128)
		routes   = make([]registry.Route, 256)
	)
	for i := range routes {
		routes[i].ID = int32(i + 1)
	}
	for i := range services {
		services[i] = newWRRTestInstance(strconv.Itoa(i), "localhost:1", 1)
		services[i].Routes = routes
	}
	b.ReportAllocs()
	for b.Loop() {
		d.ReplaceServices(services...)
	}
}

func longPeriodEndpoints() []*serviceEndpoint {
	eps := make([]*serviceEndpoint, 16)
	for i := range eps {
		eps[i] = &serviceEndpoint{weight: 100000}
	}
	eps[0].weight++
	return eps
}

func BenchmarkWeightedRoundRobinFirstPick(b *testing.B) {
	eps := longPeriodEndpoints()
	b.ReportAllocs()
	for b.Loop() {
		r := Route{eps1: eps}
		if _, err := r.weightedRoundRobinDispatch(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWeightedRoundRobinLongParallel(b *testing.B) {
	r := Route{eps1: longPeriodEndpoints()}
	if _, err := r.weightedRoundRobinDispatch(); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := r.weightedRoundRobinDispatch(); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func TestWeightedRoundRobinTableBudget(t *testing.T) {
	eps := make([]*serviceEndpoint, maxWRPeriod+1)
	for i := range eps {
		eps[i] = &serviceEndpoint{weight: 1}
	}
	eps[1].weight++
	if p := newSmoothWR(eps); len(p.seq) != 0 || p.next() != 1 {
		t.Fatal("oversized adjacent round must use the online picker")
	}
}

func TestSharedWRIndependentPicks(t *testing.T) {
	for _, weights := range [][]int{
		{5, 1, 2}, {1, 1}, {501, 500, 501}, {1301, 1302},
		{601, 701, 800}, {math.MaxInt, math.MaxInt - 1, 3},
	} {
		var (
			wg       sync.WaitGroup
			d        = NewDispatcher(cluster.WeightedRoundRobin)
			services = make([]*registry.ServiceInstance, len(weights))
			routes   = make([]*Route, 8)
		)
		for i, weight := range weights {
			s := newWRRTestInstance(strconv.Itoa(i), "localhost:"+strconv.Itoa(8000+i), weight)
			s.Routes = make([]registry.Route, len(routes))
			for j := range routes {
				s.Routes[j].ID = int32((i+j)%len(routes) + 1)
			}
			services[i] = s
		}
		d.ReplaceServices(services...)
		for i := range routes {
			r, err := d.FindRoute(int32(i + 1))
			if err != nil || r.shared == nil || r.wr != nil {
				t.Fatal("expected a lazy shared schedule", err)
			}
			routes[i] = r
			wg.Go(func() {
				ref := Route{eps1: r.eps1}
				for j := range 3000 + i {
					got, err := r.FindEndpoint()
					want, _ := ref.weightedRoundRobinDispatch()
					if err != nil || got != want {
						t.Errorf("weights %v route %d pick %d: %v", weights, r.ID(), j, err)
						return
					}
				}
			})
		}
		wg.Wait()
		first := routes[0]
		for _, r := range routes[1:] {
			if first.shared != r.shared || first.wr == r.wr {
				t.Fatal("expected a common schedule and separate pickers")
			}
			if len(first.wr.seq) > 0 && &first.wr.seq[0] != &r.wr.seq[0] {
				t.Fatal("duplicated immutable table")
			}
		}
		d.ReplaceServices(services...)
		fresh, _ := d.FindRoute(1)
		if fresh.shared == first.shared {
			t.Fatal("schedule reused across snapshots")
		}
	}
}
