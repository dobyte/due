package resolver

import (
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"github.com/dobyte/due/v2/registry"
)

func TestSnapshotOverflowOrderAndRetention(t *testing.T) {
	var (
		a    = &registry.ServiceInstance{ID: "a", State: "work", Endpoint: "grpc://a:1", Services: []string{"svc"}}
		b    = &registry.ServiceInstance{ID: "b", State: "work", Endpoint: "grpc://b:1", Services: []string{"svc"}}
		tail = make([]*registry.ServiceInstance, maxInstances+1)
		many = *a
		long = *a
	)
	tail[0], tail[1], tail[maxInstances] = a, b, a
	many.Services = make([]string, maxServices+1)
	many.Services[0] = "svc"
	long.ID = strings.Repeat("x", maxTextBytes)
	for name, list := range map[string][]*registry.ServiceInstance{
		"instances": tail,
		"services":  {a, &many, b},
		"text":      {a, &long, b},
	} {
		t.Run(name, func(t *testing.T) {
			var (
				s     Snapshot
				table = make(Table)
				want  = []string{"a:1", "a:1", "b:1"}
			)
			if name == "instances" {
				want = []string{"a:1", "b:1", "a:1"}
			}
			rows, changes := s.Update(list)
			if len(s.rows) > maxInstances || len(changes.overflow) != 1 || !changes.Full {
				t.Fatal("overflow not isolated")
			}
			if i := changes.overflow[0].position; i < len(s.rows) && s.rows[i].Services != nil {
				t.Fatal("retained an oversized record")
			}
			table.Reconcile(rows, changes, true)
			var (
				first = &rows[0].Services[0]
				got   []string
			)
			for _, addr := range table.State("svc").Addresses {
				got = append(got, addr.Addr)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("overflow order %v, want %v", got, want)
			}
			rows, changes = s.Update(list)
			if &rows[0].Services[0] != first || len(table.Reconcile(rows, changes, true)) != 0 {
				t.Fatal("identical overflow snapshot rebuilt retained routes")
			}
			rows, changes = s.Update([]*registry.ServiceInstance{a, b})
			table.Reconcile(rows, changes, true)
			if !changes.Full || len(table.State("svc").Addresses) != 2 {
				t.Fatal("overflow removal was missed")
			}
			_, changes = s.Update([]*registry.ServiceInstance{a, b})
			if changes.Full {
				t.Fatal("incremental updates did not resume")
			}
		})
	}
}

func TestSnapshotReusesMovedRows(t *testing.T) {
	var (
		s Snapshot
		a = &registry.ServiceInstance{ID: "same", State: "work", Endpoint: "grpc://a:1", Services: []string{"svc"}}
		b = &registry.ServiceInstance{ID: "same", State: "work", Endpoint: "grpc://b:1", Services: []string{"svc"}}
		c = *a
	)
	c.Weight = 3
	rows, _ := s.Update([]*registry.ServiceInstance{a, b})
	first, second := &rows[0].Services[0], &rows[1].Services[0]
	rows, _ = s.Update([]*registry.ServiceInstance{b, a})
	if &rows[0].Services[0] != second || &rows[1].Services[0] != first {
		t.Fatal("a swap rebuilt matching projections")
	}
	rows, _ = s.Update([]*registry.ServiceInstance{a, &c, b, a})
	if rows[1].weight != 3 || rows[0].weight != 1 || &rows[2].Services[0] != second || &rows[3].Services[0] != first {
		t.Fatal("duplicate identity or shifted suffix lost")
	}
	a.Services[0] = "other"
	if rows[0].Services[0] != "svc" || rows[3].Services[0] != "svc" {
		t.Fatal("cached services alias the caller's slice")
	}
}

func TestSnapshotReusesRoutingFields(t *testing.T) {
	var (
		s    Snapshot
		a    = &registry.ServiceInstance{ID: "a", Endpoint: "grpc://a:1", Services: []string{"foo", "bar"}, State: "work", Weight: 25}
		b    = &registry.ServiceInstance{ID: "b", Endpoint: "grpc://b:2", Services: []string{"foo"}, State: "work", Weight: 1}
		list = []*registry.ServiceInstance{a, b}
	)
	rows, _ := s.Update(list)
	original := rows[0]
	a.State = "busy"
	rows, changes := s.Update(list)
	if !rows[0].matches(a) || rows[0].Weight != original.Weight || &rows[0].Services[0] != &original.Services[0] || len(changes.IDs) != 0 || len(changes.Services) != 2 {
		t.Fatal("state change replaced stable fields or changed direct routing")
	}
	a.Weight = 16
	a.State = "hang"
	list[0], list[1] = list[1], list[0]
	rows, _ = s.Update(list)
	if !rows[1].matches(a) || rows[1].Weight.Value(backend.WeightAttrKey) != uint32(16) || &rows[1].Services[0] != &original.Services[0] {
		t.Fatal("moved row lost a weight or state change")
	}
	a.Services[0] = "new"
	if original.State != "work" || original.Weight.Value(backend.WeightAttrKey) != uint32(25) || original.Services[0] != "foo" {
		t.Fatal("previous projection changed")
	}
	rows, _ = s.Update(list)
	if rows[1].Services[0] != "new" || original.Services[0] != "foo" {
		t.Fatal("changed services were not copied")
	}
}

func TestWeightAttributes(t *testing.T) {
	for _, w := range []uint32{1, 2, 16, 17, 500, ^uint32(0)} {
		var (
			a = weightAttributes(w)
			b = weightAttributes(w)
		)
		if a.Value(backend.WeightAttrKey) != w || b.Value(backend.WeightAttrKey) != w || (a == b) != (w <= 16) {
			t.Fatalf("unexpected attribute or sharing for %d", w)
		}
		if a.WithValue(backend.WeightAttrKey, uint32(100)).Value(backend.WeightAttrKey) != uint32(100) || b.Value(backend.WeightAttrKey) != w {
			t.Fatal("derived attributes changed shared weight")
		}
	}
}

func TestInstanceAddressCompatibility(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"grpc://127.0.0.1:1", "127.0.0.1:1"},
		{"grpc://127.0.0.1:65535?is_secure=false", "127.0.0.1:65535"},
		{"grpc://127.0.0.1:0080?is_secure=true", "127.0.0.1:0080"},
		{"grpc://127.0.0.1:80?q=a#part", "127.0.0.1:80"},
		{"grpc://127.0.0.1:80/path", "127.0.0.1:80"},
		{"grpc://[::1]:80?is_secure=true", "[::1]:80"},
		{"grpc://[fe80::1%25eth0]:80", "[fe80::1%eth0]:80"},
		{"grpc://1.node:80", "1.node:80"},
		{"custom://host:80", "host:80"},
		{"rpcx://127.0.0.1:80", ""},
		{"grpc://127.0.0.1:0", ""},
		{"grpc://127.0.0.1:65536", ""},
		{"grpc://127.0.0.1", ""},
		{"grpc://:80", ""},
		{"grpc://", ""},
	} {
		if addr, ok := InstanceAddress(tc.raw); addr != tc.want || ok != (tc.want != "") {
			t.Errorf("%q resolved to %q, %t, want %q", tc.raw, addr, ok, tc.want)
		}
	}
}

func TestSnapshotResizeStorage(t *testing.T) {
	var (
		s    Snapshot
		a    = &registry.ServiceInstance{ID: "a", Endpoint: "grpc://a:1", State: "work", Services: []string{"svc"}}
		list = make([]*registry.ServiceInstance, maxInstances)
	)
	list[0], list[1], list[maxInstances-1] = a, a, a
	first, _ := s.Update(list)
	rows, _ := s.Update(list[1:])
	if &rows[0] != &first[0] || !rows[len(rows)-1].matches(a) {
		t.Fatal("did not reuse storage or preserve the shifted tail")
	}
	if last := &first[maxInstances-1]; !last.matches(nil) || last.Weight != nil || last.Services != nil {
		t.Fatal("removed slot retained references")
	}
	list[0] = nil
	rows, _ = s.Update(list)
	if &rows[0] != &first[0] || !rows[0].matches(nil) || !rows[1].matches(a) {
		t.Fatal("growth reused stale prefix data")
	}
	rows, _ = s.Update(list[:2])
	if cap(rows) != 2 || &rows[0] == &first[0] {
		t.Fatal("large backing array still retained")
	}
}

func TestOverflowWeightPublication(t *testing.T) {
	var (
		s       Snapshot
		table   = make(Table)
		list    = make([]*registry.ServiceInstance, maxInstances+1)
		primary = &registry.ServiceInstance{ID: "a", State: "work", Endpoint: "grpc://a:1", Services: []string{"foo", "bar"}, Weight: 17}
		backup  = &registry.ServiceInstance{ID: "b", State: "busy", Endpoint: "grpc://b:1", Services: []string{"foo", "bar"}, Weight: 100}
	)
	list[0], list[maxInstances] = primary, backup
	update := func(want uint32) {
		t.Helper()
		rows, changes := s.Update(list)
		extra := changes.overflow[0].row
		if rows[0].Weight == nil || (extra.Weight == nil) != (backup.Weight > 16) {
			t.Fatal("unexpected weight materialization")
		}
		table.Reconcile(rows, changes, true)
		foo, bar := table.State("foo").Addresses, table.State("bar").Addresses
		if len(foo) != 1 || len(bar) != 1 || foo[0].BalancerAttributes != bar[0].BalancerAttributes || foo[0].BalancerAttributes.Value(backend.WeightAttrKey) != want {
			t.Fatalf("expected one shared attribute with weight %d", want)
		}
	}
	update(17)
	original := table.State("foo")
	backup.Weight = 500
	update(17)
	if table.State("foo") != original {
		t.Fatal("lower tier republished")
	}
	primary.State = "hang"
	update(500)
	active := table.State("foo")
	update(500)
	if table.State("foo") != active {
		t.Fatal("unchanged overflow weight republished")
	}
	backup.Weight = 100
	update(100)
	if active.Addresses[0].BalancerAttributes.Value(backend.WeightAttrKey) != uint32(500) || ParseInstances(list)[maxInstances].Weight.Value(backend.WeightAttrKey) != uint32(100) {
		t.Fatal("published or standalone weight changed")
	}
	backup.Weight = 16
	update(16)
	primary.State = "work"
	update(17)
}

func TestSnapshotEndpointIndex(t *testing.T) {
	var (
		s         Snapshot
		a         = &registry.ServiceInstance{ID: "a", Endpoint: "grpc://127.0.0.1:1", State: "work", Services: []string{"foo"}}
		b         = &registry.ServiceInstance{ID: "b", Endpoint: a.Endpoint}
		c         = &registry.ServiceInstance{ID: "a", Endpoint: "grpc://host:2"}
		invalid   = &registry.ServiceInstance{ID: "d", Endpoint: "rpcx://host:3"}
		oversized = &registry.ServiceInstance{ID: "huge", Endpoint: "grpc://host:4", Services: make([]string, maxServices+1)}
		rng       = rand.New(rand.NewPCG(1, 2))
	)
	check := func(list []*registry.ServiceInstance) {
		t.Helper()
		rows, changes := s.Update(list)
		want := make(endpointIndex)
		for _, r := range rows {
			if r.endpoint != "" {
				entry := want[r.endpoint]
				entry.address, _ = InstanceAddress(r.endpoint)
				entry.refs++
				want[r.endpoint] = entry
			}
		}
		if !maps.Equal(s.endpoints, want) {
			t.Fatalf("index %v, want %v", s.endpoints, want)
		}
		var (
			full = ParseInstances(list)
			i    int
		)
		for r := range changes.instances(rows) {
			if !r.matches(list[i]) || r.Address != full[i].Address {
				t.Fatalf("mismatch at %d, got %q want %q", i, r.Address, full[i].Address)
			}
			i++
		}
		if i != len(list) {
			t.Fatalf("got %d rows, want %d", i, len(list))
		}
	}
	check([]*registry.ServiceInstance{a, a, b, c})
	check([]*registry.ServiceInstance{a, c, b})
	check([]*registry.ServiceInstance{b, c})
	check([]*registry.ServiceInstance{oversized, c, b})
	check([]*registry.ServiceInstance{c})
	list := []*registry.ServiceInstance{a, b, c, a, c, nil, invalid, b, oversized}
	for range 100 {
		rng.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
		check(list[:rng.IntN(len(list)+1)])
	}
	large := make([]*registry.ServiceInstance, maxInstances+3)
	large[1], large[maxInstances-1], large[maxInstances], large[maxInstances+2] = a, b, b, c
	check(large)
	check(large[2:])
	check(large[3:])
	check(nil)
}

func TestOverflowAddressCache(t *testing.T) {
	var (
		batch    batchAddresses
		previous []overflowRow
	)
	spill := func(raw string, w int) {
		t.Helper()
		item := &registry.ServiceInstance{ID: "a", Endpoint: raw, State: "work", Services: []string{"foo"}, Weight: w}
		row := batch.spill(item, previous)
		want, _ := InstanceAddress(raw)
		if row.Address != want || !row.matches(item) {
			t.Fatalf("incorrect overflow projection for %q", raw)
		}
		previous = append(previous, overflowRow{row: row})
	}
	spill("grpc://127.0.0.1:80?is_secure=false", 1)
	spill("grpc://127.0.0.1:80?is_secure=false", 100)
	spill("grpc://127.0.0.1:81", 2)
	if batch.transient != nil {
		t.Fatal("standard IPv4 allocated a scratch map")
	}
	for _, raw := range []string{"grpc://[::1]:80", "grpc://host:80", "rpcx://host:80", "custom://host:80", "grpc://[::1]:80"} {
		spill(raw, 3)
	}
	if len(batch.transient) != 4 {
		t.Fatal("nonstandard endpoints not cached once per batch")
	}
}
