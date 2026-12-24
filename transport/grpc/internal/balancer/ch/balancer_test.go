package ch

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/resolver"
)

type mockSubConn struct {
	balancer.SubConn
}

func TestPickerError(t *testing.T) {
	p := &Picker{err: balancer.ErrNoSubConnAvailable}
	if _, err := p.Pick(balancer.PickInfo{}); err != balancer.ErrNoSubConnAvailable {
		t.Fatalf("want ErrNoSubConnAvailable, got %v", err)
	}
}

func TestPickerSingleSubConn(t *testing.T) {
	sc := &mockSubConn{}
	p := &Picker{ring: newConsistentRing([]*hashSubConn{{sc: sc, key: "127.0.0.1:8011"}})}

	for _, method := range []string{"/a.Service/Foo", "/b.Service/Bar", "/c.Service/Baz"} {
		for range 10 {
			res, err := p.Pick(balancer.PickInfo{FullMethodName: method})
			if err != nil {
				t.Fatal(err)
			}
			if res.SubConn != sc {
				t.Fatal("should always pick the only subconn")
			}
		}
	}
}

func TestPickerDeterministic(t *testing.T) {
	subs := []*hashSubConn{
		{sc: &mockSubConn{}, key: "127.0.0.1:8011"},
		{sc: &mockSubConn{}, key: "127.0.0.1:8012"},
		{sc: &mockSubConn{}, key: "127.0.0.1:8013"},
	}
	p := &Picker{ring: newConsistentRing(subs)}

	// Repeated Pick calls with the same hash key return the same result (sticky routing).
	for _, method := range []string{"/a.Service/Foo", "/b.Service/Bar", "/c.Service/Baz", "/d.Service/Qux"} {
		first, err := p.Pick(balancer.PickInfo{FullMethodName: method})
		if err != nil {
			t.Fatal(err)
		}
		for range 100 {
			res, err := p.Pick(balancer.PickInfo{FullMethodName: method})
			if err != nil {
				t.Fatal(err)
			}
			if res.SubConn != first.SubConn {
				t.Fatalf("method %s not sticky: got different subconn", method)
			}
		}
	}
}

func TestPickerContextKey(t *testing.T) {
	subs := []*hashSubConn{
		{sc: &mockSubConn{}, key: "127.0.0.1:8011"},
		{sc: &mockSubConn{}, key: "127.0.0.1:8012"},
	}
	p := &Picker{ring: newConsistentRing(subs)}

	// The same hash key routes to the same node under different methods.
	ctx := WithHashKey(context.Background(), "user-1001")
	var first balancer.SubConn
	for _, method := range []string{"/a.Service/Foo", "/b.Service/Bar", "/c.Service/Baz"} {
		res, err := p.Pick(balancer.PickInfo{Ctx: ctx, FullMethodName: method})
		if err != nil {
			t.Fatal(err)
		}
		if first == nil {
			first = res.SubConn
		} else if res.SubConn != first {
			t.Fatalf("hash key user-1001 routed to different subconns across methods")
		}
	}
}

func TestPickerDistribution(t *testing.T) {
	subs := []*hashSubConn{
		{sc: &mockSubConn{}, key: "127.0.0.1:8011"},
		{sc: &mockSubConn{}, key: "127.0.0.1:8012"},
		{sc: &mockSubConn{}, key: "127.0.0.1:8013"},
	}
	p := &Picker{ring: newConsistentRing(subs)}

	// A large number of distinct keys should cover all nodes.
	counts := make(map[balancer.SubConn]int)
	for i := range 3000 {
		res, err := p.Pick(balancer.PickInfo{FullMethodName: "/svc.Method" + strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		counts[res.SubConn]++
	}

	if len(counts) != len(subs) {
		t.Errorf("not all subconns received requests: %v", counts)
	}
}

func TestPickerRebalance(t *testing.T) {
	a, b, c := &mockSubConn{}, &mockSubConn{}, &mockSubConn{}
	subs := []*hashSubConn{
		{sc: a, key: "127.0.0.1:8011"},
		{sc: b, key: "127.0.0.1:8012"},
		{sc: c, key: "127.0.0.1:8013"},
	}
	p := &Picker{ring: newConsistentRing(subs)}

	// Record the initial routing for a batch of keys.
	keys := make([]string, 0, 1000)
	for i := range 1000 {
		keys = append(keys, "key-"+strconv.Itoa(i))
	}
	initial := make(map[string]balancer.SubConn)
	for _, k := range keys {
		res, err := p.Pick(balancer.PickInfo{FullMethodName: k})
		if err != nil {
			t.Fatal(err)
		}
		initial[k] = res.SubConn
	}

	// Rebuild the ring after removing node c; only the affected keys migrate.
	p2 := &Picker{ring: newConsistentRing(subs[:2])}
	moved := 0
	for _, k := range keys {
		res, err := p2.Pick(balancer.PickInfo{FullMethodName: k})
		if err != nil {
			t.Fatal(err)
		}
		if res.SubConn != initial[k] {
			moved++
		}
	}

	// Removing 1 of 3 nodes should theoretically migrate about 1/3 of the keys.
	if moved < 200 || moved > 450 {
		t.Errorf("rebalance ratio unexpected: moved=%d/1000", moved)
	}
}

func TestGetHashKey(t *testing.T) {
	if key := getHashKey(context.Background()); key != "" {
		t.Errorf("want empty key for nil ctx, got %q", key)
	}

	ctx := WithHashKey(context.Background(), "user-2002")
	if key := getHashKey(ctx); key != "user-2002" {
		t.Errorf("want user-2002, got %q", key)
	}
}

func TestVirtualHashesPreserveRingKeys(t *testing.T) {
	for _, key := range []string{"127.0.0.1:1234", "[2001:db8::42]:12345", "host:1\x00server-a\x00host:2\x00server-b"} {
		for i, hash := range virtualHashes(key) {
			if hash != hashKey(key+"#"+strconv.Itoa(i)) {
				t.Fatalf("changed ring point %q #%d", key, i)
			}
		}
	}
}

func TestTiedRingPointsIgnoreInputOrder(t *testing.T) {
	var (
		points [virtualNodes]uint32
		a      = &hashSubConn{sc: &mockSubConn{}, key: "a", hashes: &points}
		b      = &hashSubConn{sc: &mockSubConn{}, key: "b", hashes: &points}
	)
	// Simulate equal points to exercise both tie breakers without relying
	// on a particular hash function or Go's map iteration order.
	for _, members := range [][]*hashSubConn{{a, b}, {b, a}} {
		ring := newConsistentRing(members)
		for i, node := range ring.nodes {
			if node.member.key != []string{"a", "b"}[i/virtualNodes] || node.index != uint32(i%virtualNodes) {
				t.Fatalf("unstable tie at %d: %v#%d", i, node.member.key, node.index)
			}
		}
	}
}

func TestMergeMatchesFullRing(t *testing.T) {
	var (
		collisions  [virtualNodes]uint32
		a           = &hashSubConn{sc: &mockSubConn{}, key: "a", hashes: &collisions}
		b           = &hashSubConn{sc: &mockSubConn{}, key: "b", hashes: &collisions}
		c           = &hashSubConn{sc: &mockSubConn{}, key: "c"}
		d           = &hashSubConn{sc: &mockSubConn{}, key: "d"}
		replacement = &hashSubConn{sc: c.sc, key: "e"}
	)
	picker := func(entries []*hashSubConn) *Picker {
		p := &Picker{members: make(map[balancer.SubConn]*hashSubConn, len(entries))}
		for _, m := range entries {
			p.members[m.sc] = m
		}
		return p
	}
	var (
		initial = []*hashSubConn{b, c, d}
		old     = picker(initial)
	)
	large := slices.Clone(initial)
	for i := range 16 {
		large = append(large, &hashSubConn{sc: &mockSubConn{}, key: strconv.Itoa(i)})
	}
	old.ring = newConsistentRing(initial)
	for _, entries := range [][]*hashSubConn{{a, b, c, d}, {a, c, d}, {b, replacement, d}, {d, b, a, c},
		large, large[2:], large, {a, b, replacement, d}, large, {a, b}} {
		var (
			saved = slices.Clone(old.ring.nodes)
			next  = picker(entries)
			want  = newConsistentRing(entries)
		)
		next.ring = next.mergeRing(old, slices.Clone(entries))
		if !slices.Equal(saved, old.ring.nodes) {
			t.Fatal("changed published ring")
		}
		if !slices.Equal(next.ring.nodes, want.nodes) {
			t.Fatal("incremental points differ from full sort")
		}
		old = next
	}
}

func BenchmarkMergeDepartures(b *testing.B) {
	const n = 256
	var (
		members = make([]*hashSubConn, n)
		old     = &Picker{members: make(map[balancer.SubConn]*hashSubConn, n)}
	)
	for i := range members {
		key := strconv.Itoa(i)
		members[i] = &hashSubConn{sc: &mockSubConn{}, key: key, hashes: virtualHashes(key)}
		old.members[members[i].sc] = members[i]
	}
	old.ring = newConsistentRing(members)
	for _, removed := range []int{1, 2, 6, 128, 254} {
		b.Run(strconv.Itoa(removed), func(b *testing.B) {
			var (
				ready = members[removed:]
				next  = &Picker{members: make(map[balancer.SubConn]*hashSubConn, len(ready))}
			)
			for _, m := range ready {
				next.members[m.sc] = m
			}
			if !slices.Equal(next.mergeRing(old, ready).nodes, newConsistentRing(ready).nodes) {
				b.Fatal("merged ring differs from a full rebuild")
			}
			b.ReportAllocs()
			for b.Loop() {
				next.mergeRing(old, ready)
			}
		})
	}
}

func (*mockSubConn) Shutdown() {}

type ringChannel struct{ balancer.ClientConn }

func (*ringChannel) UpdateState(balancer.State) {}

func TestRingRecoveryCache(t *testing.T) {
	for _, n := range []int{3, maxCachedMembers, maxCachedMembers + 1} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			var (
				b     = (&Builder{}).Build(&ringChannel{}, balancer.BuildOptions{}).(*Balancer)
				state balancer.ClientConnState
				conns = make([]*mockSubConn, n)
			)
			for i := range conns {
				var (
					sc   = &mockSubConn{}
					key  = strconv.Itoa(i)
					addr = resolver.Address{Addr: key}
				)
				conns[i] = sc
				state.ResolverState.Addresses = append(state.ResolverState.Addresses, addr)
				b.subConns[sc] = backend.Route{Key: key, Endpoint: resolver.Endpoint{Addresses: []resolver.Address{addr}}}
				b.scStates[sc] = connectivity.Ready
				b.cse.RecordTransition(connectivity.Shutdown, connectivity.Ready)
			}
			b.publishPicker(false)
			set := func(i int, state connectivity.State) {
				b.UpdateSubConnState(conns[i], balancer.SubConnState{ConnectivityState: state})
			}
			full := b.picker
			set(0, connectivity.Connecting)
			partial := b.picker
			if n > maxCachedMembers {
				if b.prior != nil {
					t.Fatal("retained oversized ring")
				}
				b.Close()
				return
			}
			set(0, connectivity.Ready)
			if b.picker != full || b.prior != partial {
				t.Fatal("did not restore full ring")
			}
			set(0, connectivity.Connecting)
			if b.picker != partial {
				t.Fatal("did not restore partial ring")
			}
			set(0, connectivity.Ready)
			set(1, connectivity.Connecting)
			if b.picker == partial || b.picker.(*Picker).members[conns[1]] != nil {
				t.Fatal("reused a ring with a different missing member")
			}
			if err := b.UpdateClientConnState(state); err != nil {
				t.Fatal(err)
			}
			if b.prior != nil {
				t.Fatal("cached ring survived resolver refresh")
			}
			set(1, connectivity.Ready)
			if b.prior != nil {
				t.Fatal("growing ready set retained a ring")
			}
			set(1, connectivity.Connecting)
			route := b.subConns[conns[1]]
			route.Key = "changed"
			b.subConns[conns[1]] = route
			set(1, connectivity.Ready)
			if b.picker.(*Picker).members[conns[1]].key != route.Key {
				t.Fatal("reused a ring after a key change")
			}
			set(1, connectivity.Connecting)
			set(1, connectivity.Shutdown)
			if b.prior != nil {
				t.Fatal("cached ring retained a shut down member")
			}
			set(0, connectivity.Connecting)
			b.Close()
			if b.prior != nil || b.picker != nil {
				t.Fatal("retained ring after close")
			}
		})
	}
}
