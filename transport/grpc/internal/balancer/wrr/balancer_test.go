package wrr

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/attributes"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/resolver"
)

type mockSubConn struct {
	balancer.SubConn
}

func (*mockSubConn) Connect()  {}
func (*mockSubConn) Shutdown() {}

type mockClientConn struct {
	balancer.ClientConn
	conns   map[string]balancer.SubConn
	state   balancer.State
	created int
}

func (c *mockClientConn) NewSubConn(addrs []resolver.Address, _ balancer.NewSubConnOptions) (balancer.SubConn, error) {
	sc := &mockSubConn{}
	c.conns[addrs[0].Addr] = sc
	c.created++
	return sc, nil
}

func (c *mockClientConn) UpdateState(state balancer.State) { c.state = state }

func TestWeightChangeReusesReadyConnections(t *testing.T) {
	var (
		cc = &mockClientConn{conns: make(map[string]balancer.SubConn)}
		b  = (&Builder{}).Build(cc, balancer.BuildOptions{})
	)
	defer b.Close()
	for _, weight := range []int{1, 9, 0} {
		addrs := []resolver.Address{{Addr: "a"}, {Addr: "b"}}
		if weight > 0 {
			addrs[0].Attributes = attributes.New(WeightAttrKey, uint32(weight))
		}
		if err := b.UpdateClientConnState(balancer.ClientConnState{ResolverState: resolver.State{Addresses: addrs}}); err != nil {
			t.Fatal(err)
		}
		if weight == 1 {
			for _, sc := range cc.conns {
				b.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Ready})
			}
		}
		if cc.created != 2 || cc.state.ConnectivityState != connectivity.Ready {
			t.Fatal("weight change disrupted ready connections")
		}
		var count int
		for range 10 {
			pick, err := cc.state.Picker.Pick(balancer.PickInfo{})
			if err != nil {
				t.Fatal(err)
			}
			if pick.SubConn == cc.conns["a"] {
				count++
			}
		}
		if want := 10 * max(1, weight) / (max(1, weight) + 1); count != want {
			t.Fatalf("weight %d: picked a %d times, want %d", weight, count, want)
		}
	}
}

func TestPickerNoSubConn(t *testing.T) {
	p := &Picker{err: balancer.ErrNoSubConnAvailable}
	if _, err := p.Pick(balancer.PickInfo{}); err != balancer.ErrNoSubConnAvailable {
		t.Fatalf("want ErrNoSubConnAvailable, got %v", err)
	}
}

func TestPickerSingleSubConn(t *testing.T) {
	sc := &mockSubConn{}
	p := newPicker([]weightedSubConn{{sc: sc, weight: 5}})

	for range 100 {
		res, err := p.Pick(balancer.PickInfo{})
		if err != nil {
			t.Fatal(err)
		}
		if res.SubConn != sc {
			t.Fatal("should always pick the only subconn")
		}
	}
}

func TestPickerWeightedDistribution(t *testing.T) {
	subs := []weightedSubConn{
		{sc: &mockSubConn{}, weight: 3},
		{sc: &mockSubConn{}, weight: 1},
	}
	p := newPicker(subs)

	const total = 60000
	counts := make(map[balancer.SubConn]int)
	for range total {
		res, err := p.Pick(balancer.PickInfo{})
		if err != nil {
			t.Fatal(err)
		}
		counts[res.SubConn]++
	}

	// With a 3:1 weight ratio, 60000 samples should be close to 45000:15000.
	want := total * 3 / 4
	if got := counts[subs[0].sc]; got < want-500 || got > want+500 {
		t.Errorf("weighted distribution mismatch: first=%d want ~%d", got, want)
	}
	if got := counts[subs[1].sc]; got < total/4-500 || got > total/4+500 {
		t.Errorf("weighted distribution mismatch: second=%d want ~%d", got, total/4)
	}
}

func TestPickerConcurrentSafe(t *testing.T) {
	const (
		workers = 8
		picks   = 20000
	)
	for _, tc := range []struct{ members, weight int }{
		{2, 1}, {2, 3}, {2, 4999}, {257, 64},
	} {
		var (
			wg      sync.WaitGroup
			count   atomic.Int64
			first   = &mockSubConn{}
			entries = make([]weightedSubConn, tc.members)
		)
		entries[0] = weightedSubConn{sc: first, weight: uint32(tc.weight)}
		for i := range entries[1:] {
			entries[i+1] = weightedSubConn{sc: &mockSubConn{}, weight: 1}
		}
		p := newPicker(entries)
		for range workers {
			wg.Go(func() {
				var hits int64
				for range picks {
					pick, err := p.Pick(balancer.PickInfo{})
					if err != nil {
						t.Error(err)
						return
					}
					if pick.SubConn == first {
						hits++
					}
				}
				count.Add(hits)
			})
		}
		wg.Wait()
		if got, want := count.Load(), int64(workers*picks*tc.weight/(tc.weight+tc.members-1)); got != want {
			t.Fatalf("weight %d: got %d picks, want %d", tc.weight, got, want)
		}
	}
}

func TestGetWeight(t *testing.T) {
	// The default weight is 1 when there are no attributes.
	if w := getWeight(resolver.Address{}); w != 1 {
		t.Errorf("want default weight 1, got %d", w)
	}

	// Read the weight attribute attached by the resolver.
	addr := resolver.Address{Attributes: attributes.New(WeightAttrKey, uint32(5))}
	if w := getWeight(addr); w != 5 {
		t.Errorf("want weight 5, got %d", w)
	}

	// A zero weight falls back to 1.
	addr = resolver.Address{Attributes: attributes.New(WeightAttrKey, uint32(0))}
	if w := getWeight(addr); w != 1 {
		t.Errorf("want weight 1 for zero weight, got %d", w)
	}
}

func TestRepeatedSnapshotsPreserveWeights(t *testing.T) {
	var (
		count int
		cc    = &mockClientConn{conns: make(map[string]balancer.SubConn)}
		b     = (&Builder{}).Build(cc, balancer.BuildOptions{})
		state = balancer.ClientConnState{ResolverState: resolver.State{Addresses: []resolver.Address{
			{Addr: "a", Attributes: attributes.New(WeightAttrKey, uint32(3))}, {Addr: "b"},
		}}}
	)
	defer b.Close()
	if err := b.UpdateClientConnState(state); err != nil {
		t.Fatal(err)
	}
	for _, sc := range cc.conns {
		b.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Ready})
	}
	for range 100 {
		if err := b.UpdateClientConnState(state); err != nil {
			t.Fatal(err)
		}
		pick, err := cc.state.Picker.Pick(balancer.PickInfo{})
		if err != nil {
			t.Fatal(err)
		}
		if pick.SubConn == cc.conns["a"] {
			count++
		}
	}
	if count != 75 {
		t.Fatalf("got %d:%d, want 75:25", count, 100-count)
	}
}

func TestCycleMatchesSmoothPicker(t *testing.T) {
	// Give the last slot most of the weight to exercise both index widths.
	weightsFor := func(n, period int) []int {
		weights := make([]int, n)
		for i := range weights {
			weights[i] = 1
		}
		weights[n-1] = period - n + 1
		return weights
	}
	for _, tc := range []struct {
		weights []int
		period  int
	}{
		{[]int{9, 6, 3}, 6},
		{[]int{1, 4, 2, 3}, 10},
		{[]int{70000, 20000, 10000}, 10},
		{[]int{1024, 1}, 1025},
		{[]int{4095, 1}, 4096},
		{[]int{4096, 1}, 4097},
		{weightsFor(256, 8192), 8192},
		{weightsFor(256, 8193), 0},
		{weightsFor(257, 4096), 4096},
		{weightsFor(257, 4097), 0},
	} {
		var (
			total   int
			weights = tc.weights
			entries = make([]weightedSubConn, len(weights))
			current = make([]int, len(weights))
		)
		for i, w := range weights {
			total += w
			entries[i] = weightedSubConn{sc: &mockSubConn{}, weight: uint32(w)}
		}
		p := newPicker(entries)
		for i := range 3 * maxCycleBytes {
			best := 0
			for j, w := range weights {
				current[j] += w
				if current[j] > current[best] {
					best = j
				}
			}
			current[best] -= total
			got, err := p.Pick(balancer.PickInfo{})
			if err != nil || got.SubConn != entries[best].sc {
				t.Fatalf("%v pick %d diverged from smooth rotation", weights, i)
			}
		}
		if p.published.Load() != (tc.period != 0) || len(p.cycle8)+len(p.cycle16) != tc.period ||
			cap(p.cycle8)+2*cap(p.cycle16) > maxCycleBytes ||
			(tc.period > 0 && (len(weights) <= 256) != (p.cycle8 != nil)) {
			t.Fatalf("%d members, want period %d, got %d byte and %d wide slots", len(weights), tc.period, len(p.cycle8), len(p.cycle16))
		}
	}
}

func TestRefreshDuringSmoothRotation(t *testing.T) {
	var (
		cc    = &mockClientConn{conns: make(map[string]balancer.SubConn)}
		b     = (&Builder{}).Build(cc, balancer.BuildOptions{})
		state = balancer.ClientConnState{ResolverState: resolver.State{Addresses: []resolver.Address{
			{Addr: "a", BalancerAttributes: attributes.New(WeightAttrKey, uint32(maxCycleBytes))},
			{Addr: "b"}, {Addr: "idle"},
		}}}
		wg sync.WaitGroup
	)
	defer b.Close()
	if err := b.UpdateClientConnState(state); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"a", "b"} {
		b.UpdateSubConnState(cc.conns[key], balancer.SubConnState{ConnectivityState: connectivity.Ready})
	}
	p := cc.state.Picker.(*Picker)
	if len(p.subConns) != 2 || cap(p.subConns) != 2 {
		t.Fatal("allocated slots for idle members")
	}
	// The normalized period exceeds maxCycleBytes so every pick mutates weights.
	wg.Go(func() {
		for range 10000 {
			if _, err := p.Pick(balancer.PickInfo{}); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range 500 {
		// Force weight validation even though the effective value is unchanged.
		state.ResolverState.Addresses[0].BalancerAttributes = attributes.New(WeightAttrKey, uint32(maxCycleBytes))
		if err := b.UpdateClientConnState(state); err != nil {
			t.Error(err)
			break
		}
	}
	wg.Wait()
	if cc.state.Picker != p {
		t.Fatal("refresh reset the active rotation")
	}
}

func BenchmarkLongCycle(b *testing.B) {
	for _, n := range []int{8, 64, 256} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			entries := make([]weightedSubConn, n)
			for i := range entries {
				entries[i] = weightedSubConn{sc: &mockSubConn{}, weight: uint32(6000/n + i%3)}
			}
			p := newPicker(entries)
			// Finish the first smooth cycle before measuring steady-state picks.
			for range maxCycleBytes {
				p.Pick(balancer.PickInfo{})
			}
			b.Run("Serial", func(b *testing.B) {
				for b.Loop() {
					p.Pick(balancer.PickInfo{})
				}
			})
			b.Run("Parallel", func(b *testing.B) {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						p.Pick(balancer.PickInfo{})
					}
				})
			})
		})
	}
}
