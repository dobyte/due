package resolver_test

import (
	"net/url"
	"strconv"
	"sync"
	"testing"

	"github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"github.com/dobyte/due/transport/grpc/v2/internal/resolver/direct"
	"github.com/dobyte/due/transport/grpc/v2/internal/resolver/discovery"
	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc/balancer"
	grpcresolver "google.golang.org/grpc/resolver"
)

type recordingConn struct {
	grpcresolver.ClientConn
	onUpdate  func()
	addresses []grpcresolver.Address
}

func (c *recordingConn) UpdateState(s grpcresolver.State) error {
	// An overlapping callback would let the initial snapshot win.
	if f := c.onUpdate; f != nil {
		c.onUpdate = nil
		f()
	}
	c.addresses = s.Addresses
	return nil
}

func TestSubscribeDuringInitialUpdate(t *testing.T) {
	for _, b := range []resolver.Builder{direct.NewBuilder(), discovery.NewBuilder()} {
		t.Run(b.Scheme(), func(t *testing.T) {
			var (
				target    = grpcresolver.Target{URL: url.URL{Scheme: b.Scheme(), Host: "reward"}}
				cc        = &recordingConn{}
				other     = &recordingConn{}
				instances = []*registry.ServiceInstance{{
					ID: "reward", State: cluster.Work.String(), Services: []string{"reward"},
					Endpoint: "grpc://127.0.0.1:9000",
				}}
			)
			cc.onUpdate = func() {
				var wg sync.WaitGroup
				wg.Go(func() {
					b.UpdateStates(instances)
					b.UpdateStates(nil)
					b.UpdateStates(instances)
				})
				wg.Wait()
			}
			first, err := b.Build(target, cc, grpcresolver.BuildOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer first.Close()
			if len(cc.addresses) != 1 || cc.addresses[0].Addr != "127.0.0.1:9000" {
				t.Fatalf("missed update during initial delivery: %v", cc.addresses)
			}
			second, err := b.Build(target, other, grpcresolver.BuildOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer second.Close()
			if len(other.addresses) != 1 {
				t.Fatal("missing initial address")
			}
			first.Close()
			b.UpdateStates(nil)
			if len(other.addresses) != 0 || len(cc.addresses) != 1 {
				t.Fatalf("unexpected addresses after removal: first=%v second=%v", cc.addresses, other.addresses)
			}
		})
	}
}

func TestMixedProtocols(t *testing.T) {
	for _, b := range []resolver.Builder{direct.NewBuilder(), discovery.NewBuilder()} {
		t.Run(b.Scheme(), func(t *testing.T) {
			b.UpdateStates([]*registry.ServiceInstance{
				{ID: "reward", State: "work", Endpoint: "rpcx://127.0.0.1:9001", Services: []string{"reward"}},
				{ID: "compatible", State: "busy", Endpoint: "grpc://127.0.0.1:9002", Services: []string{"reward"}},
			})
			cc := &recordingConn{}
			r, err := b.Build(grpcresolver.Target{URL: url.URL{Scheme: b.Scheme(), Host: "reward"}}, cc, grpcresolver.BuildOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			if b.Scheme() == "direct" {
				if len(cc.addresses) != 0 {
					t.Fatalf("wrong transport: %v", cc.addresses)
				}
			} else if len(cc.addresses) != 1 || cc.addresses[0].Addr != "127.0.0.1:9002" {
				t.Fatalf("unexpected addresses: %v", cc.addresses)
			}
		})
	}
}

type countingConn struct {
	grpcresolver.ClientConn
	calls  int
	reject bool
}

func (c *countingConn) UpdateState(s grpcresolver.State) error {
	c.calls++
	if c.reject {
		return balancer.ErrBadResolverState
	}
	// grpc-go may change its copy. The next comparison must use the original.
	if len(s.Addresses) > 0 {
		s.Addresses[0].Addr = "changed"
	}
	return nil
}
func (*countingConn) ReportError(error) {}

func TestRefreshOnlyChangedTargets(t *testing.T) {
	for _, b := range []resolver.Builder{direct.NewBuilder(), discovery.NewBuilder()} {
		t.Run(b.Scheme(), func(t *testing.T) {
			var (
				before int
				cc     = &countingConn{}
				target = grpcresolver.Target{URL: url.URL{Scheme: b.Scheme(), Host: "foo"}}
				a      = &registry.ServiceInstance{ID: "foo", State: "work", Services: []string{"foo"}, Endpoint: "grpc://host:1234", Weight: 1}
				other  = &registry.ServiceInstance{ID: "bar", State: "work", Services: []string{"bar"}, Endpoint: "grpc://host:1235"}
				second = &registry.ServiceInstance{ID: "foo", State: "work", Services: []string{"foo"}, Endpoint: "grpc://host:1236"}
			)
			r, err := b.Build(target, cc, grpcresolver.BuildOptions{})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			b.UpdateStates(nil)
			b.UpdateStates([]*registry.ServiceInstance{other})
			if cc.calls != 1 {
				t.Fatalf("unexpected empty deliveries %d", cc.calls)
			}
			b.UpdateStates([]*registry.ServiceInstance{a, other})
			other.Endpoint = "grpc://host:4567"
			b.UpdateStates([]*registry.ServiceInstance{a, other})
			if cc.calls != 2 {
				t.Fatal("unrelated change reached subscriber")
			}
			a.Weight = 2
			b.UpdateStates([]*registry.ServiceInstance{a})
			if b.Scheme() == "discovery" && cc.calls != 3 || b.Scheme() == "direct" && cc.calls != 2 {
				t.Fatal("wrong weight update")
			}
			before = cc.calls
			b.UpdateStates([]*registry.ServiceInstance{a, second})
			b.UpdateStates([]*registry.ServiceInstance{second, a})
			cc.reject = true
			b.UpdateStates(nil)
			cc.reject = false
			b.UpdateStates(nil)
			b.UpdateStates(nil)
			if cc.calls != before+4 {
				t.Fatalf("reorder or failed delivery lost: %d", cc.calls-before)
			}
		})
	}
}

func TestRefreshIndexesTargetsAndRetries(t *testing.T) {
	var (
		s       resolver.Subscriptions
		reads   [4]int
		cc      = &countingConn{reject: true}
		changed = resolver.Updates{"a": {}}
	)
	for i, name := range []string{"a", "b", "c", "a"} {
		conn := &countingConn{}
		if i == 1 {
			conn = cc
		}
		watch := s.Watch(name, conn, func() *grpcresolver.State {
			reads[i]++
			return nil
		})
		t.Cleanup(watch.Close)
	}
	cc.reject = false
	// More changes than watched targets: include both watchers of a and retry b.
	s.Refresh(resolver.Updates{"a": {}, "x": {}, "y": {}, "z": {}})
	s.Refresh(changed)
	s.Refresh(nil)
	if reads != [4]int{3, 2, 1, 3} || cc.calls != 2 {
		t.Fatalf("unexpected target reads %v, retry deliveries %d", reads, cc.calls)
	}
}

type rejectingConn struct {
	countingConn
	duringReject func()
}

func (c *rejectingConn) UpdateState(state grpcresolver.State) error {
	if f := c.duringReject; f != nil {
		c.duringReject = nil
		c.calls++
		f()
		return balancer.ErrBadResolverState
	}
	return c.countingConn.UpdateState(state)
}

func TestRefreshDuringRejectionAndClose(t *testing.T) {
	var (
		s     resolver.Subscriptions
		reads int
		cc    = &rejectingConn{duringReject: func() { s.Refresh(nil) }}
		keys  = resolver.Updates{"svc": {}}
	)
	watch := s.Watch("svc", cc, func() *grpcresolver.State {
		reads++
		if reads > 2 {
			return &grpcresolver.State{Addresses: []grpcresolver.Address{{Addr: "host:1"}}}
		}
		return nil
	})
	if cc.calls != 2 {
		t.Fatalf("refresh racing a rejected update was lost, calls %d", cc.calls)
	}
	cc.duringReject = func() {
		var wg sync.WaitGroup
		wg.Go(func() { s.Refresh(keys) })
		wg.Go(watch.Close)
		wg.Wait()
	}
	s.Refresh(keys)
	s.Refresh(keys)
	if reads != 3 || cc.calls != 3 {
		t.Fatalf("closed subscription still active, reads %d, calls %d", reads, cc.calls)
	}
}

func BenchmarkRefreshSubscriptions(b *testing.B) {
	rows := make([]resolver.Instance, 4096)
	for i := range rows {
		rows[i] = resolver.Instance{ID: strconv.Itoa(i), Address: "host:1"}
	}
	keys := make(resolver.Table).Reconcile(rows, resolver.Changes{Full: true}, false)
	for _, n := range []int{0, 16, 256, 4096} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var s resolver.Subscriptions
			for i := range n {
				s.Watch(strconv.Itoa(i), &countingConn{}, func() *grpcresolver.State { return nil })
			}
			b.ReportAllocs()
			for b.Loop() {
				s.Refresh(keys)
			}
		})
	}
}
