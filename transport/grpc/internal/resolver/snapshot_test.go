package resolver_test

import (
	"math/rand/v2"
	"net/url"
	"slices"
	"testing"

	"github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"github.com/dobyte/due/transport/grpc/v2/internal/resolver/direct"
	"github.com/dobyte/due/transport/grpc/v2/internal/resolver/discovery"
	"github.com/dobyte/due/v2/registry"
	grpcresolver "google.golang.org/grpc/resolver"
)

func TestIncrementalMatchesFullUpdate(t *testing.T) {
	for _, factory := range []func() resolver.Builder{
		func() resolver.Builder { return direct.NewBuilder() },
		func() resolver.Builder { return discovery.NewBuilder() },
	} {
		t.Run(factory().Scheme(), func(t *testing.T) {
			var (
				snapshot    resolver.Snapshot
				incremental = factory()
				reference   = factory()
				names       = []string{"a", "b", "c", "shared", "other"}
				got         = make([]recordingConn, len(names))
				want        = make([]recordingConn, len(names))
			)
			for i, name := range names {
				target := grpcresolver.Target{URL: url.URL{Scheme: incremental.Scheme(), Host: name}}
				for builder, cc := range map[resolver.Builder]*recordingConn{incremental: &got[i], reference: &want[i]} {
					r, err := builder.Build(target, cc, grpcresolver.BuildOptions{})
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(r.Close)
				}
			}
			update := func(list ...*registry.ServiceInstance) {
				t.Helper()
				parsed, changes := snapshot.Update(list)
				incremental.UpdateParsed(parsed, changes)
				reference.UpdateStates(list)
				for i, name := range names {
					if !slices.EqualFunc(got[i].addresses, want[i].addresses, grpcresolver.Address.Equal) {
						t.Fatalf("target %s got %v want %v", name, got[i].addresses, want[i].addresses)
					}
				}
			}
			var (
				a = &registry.ServiceInstance{ID: "a", Endpoint: "grpc://a:1", Services: []string{"shared", "a"}, State: "work", Weight: 2}
				b = &registry.ServiceInstance{ID: "b", Endpoint: "grpc://b:1", Services: []string{"b", "shared"}, State: "busy"}
				c = &registry.ServiceInstance{ID: "a", Endpoint: "grpc://c:1", Services: []string{"c", "shared"}, State: "work"}
			)
			update()
			update(a, nil, b, c)
			update(a, b, c)
			update(a, b, c)
			a.Weight = 10
			update(a, b, c)
			update(c, b, a)
			c.State = "hang"
			a.Services[0] = "other"
			update(c, b, a)
			a.Endpoint = "rpcx://a:1"
			update(c, b, a)
			c.ID = "c"
			c.Endpoint = b.Endpoint
			update(c, b, a)
			update(c, a)
			update(nil, c, a, nil)
			update()
			large := make([]*registry.ServiceInstance, 4097)
			large[2000], large[4096] = b, c
			update(large...)
			large[4096] = a
			update(large...)
			large[0], large[4095] = a, c
			for _, i := range []int{0, 2000, 4095} {
				full := large[:4096]
				small := slices.Delete(slices.Clone(full), i, i+1)
				update(full...)
				update(small...)
				update(full...)
				update(large...)
			}
			update(c)
			update()
			// Exercise reorders, duplicate identities, empty slots, insertions and removals.
			var (
				rng       = rand.New(rand.NewPCG(1, 2))
				duplicate = *b
				list      = []*registry.ServiceInstance{nil, a, b, c, b, &duplicate, nil, c}
			)
			duplicate.Weight = 7
			for range 200 {
				rng.Shuffle(len(list), func(i, j int) { list[i], list[j] = list[j], list[i] })
				b.Weight = rng.IntN(4)
				update(list[:rng.IntN(len(list)+1)]...)
			}
		})
	}
}

func TestSameSnapshotRetriesRejectedDelivery(t *testing.T) {
	var (
		snapshot resolver.Snapshot
		b        = discovery.NewBuilder()
		cc       = &countingConn{}
		item     = &registry.ServiceInstance{ID: "id", State: "work", Services: []string{"svc"}, Endpoint: "grpc://host:123"}
	)
	r, err := b.Build(grpcresolver.Target{URL: url.URL{Host: "svc"}}, cc, grpcresolver.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cc.reject = true
	b.UpdateParsed(snapshot.Update([]*registry.ServiceInstance{item}))
	cc.reject = false
	item.Metadata = map[string]string{"zone": "new"}
	for range 2 {
		rows, changes := snapshot.Update([]*registry.ServiceInstance{item})
		if changes.Full || len(changes.IDs)+len(changes.Services) != 0 {
			t.Fatal("metadata changed routing")
		}
		b.UpdateParsed(rows, changes)
	}
	if cc.calls != 3 {
		t.Fatalf("expected initial, rejection, one retry; got %d calls", cc.calls)
	}
}

func TestWeightChangeAffectsOnlyRelatedServices(t *testing.T) {
	var (
		snapshot resolver.Snapshot
		a        = &registry.ServiceInstance{ID: "one", Services: []string{"a", "shared"}, Endpoint: "grpc://host:123", State: "work"}
		b        = &registry.ServiceInstance{ID: "two", Services: []string{"b", "shared"}, Endpoint: "grpc://host:456", State: "work"}
		list     = []*registry.ServiceInstance{a, b}
	)
	snapshot.Update(list)
	a.Weight = 2
	_, changes := snapshot.Update(list)
	if changes.Full || len(changes.IDs) != 0 || len(changes.Services) != 2 {
		t.Fatalf("unexpected changes %+v", changes)
	}
	if _, ok := changes.Services["b"]; ok {
		t.Fatal("unrelated service rebuilt")
	}
}
