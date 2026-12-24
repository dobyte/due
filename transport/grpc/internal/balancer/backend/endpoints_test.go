package backend_test

import (
	"testing"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/ch"
	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/random"
	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/wrr"
	"github.com/dobyte/due/v2/errors"
	"google.golang.org/grpc/attributes"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/resolver"
)

type subConn struct {
	balancer.SubConn
	addresses []resolver.Address
	closed    bool
}

func (s *subConn) UpdateAddresses(addrs []resolver.Address) { s.addresses = addrs }
func (*subConn) Connect()                                   {}
func (s *subConn) Shutdown()                                { s.closed = true }

type channel struct {
	balancer.ClientConn
	updates int
	state   balancer.State
	created []*subConn
}

func (c *channel) NewSubConn(addrs []resolver.Address, _ balancer.NewSubConnOptions) (balancer.SubConn, error) {
	sc := &subConn{addresses: addrs}
	c.created = append(c.created, sc)
	return sc, nil
}

func (c *channel) UpdateState(state balancer.State) {
	c.updates++
	c.state = state
}

func TestEndpointUpdates(t *testing.T) {
	for _, builder := range []balancer.Builder{&random.Builder{}, &wrr.Builder{}, &ch.Builder{}} {
		t.Run(builder.Name(), func(t *testing.T) {
			var (
				multi *subConn
				md    = metadata.Pairs("region", "west")
				cc    = &channel{}
				b     = builder.Build(cc, balancer.BuildOptions{})
				state = resolver.State{Endpoints: []resolver.Endpoint{
					{Addresses: []resolver.Address{{Addr: "a"}, {Addr: "backup"}}, Attributes: attributes.New(wrr.WeightAttrKey, uint32(3))},
					{Addresses: []resolver.Address{{Addr: "b"}}},
				}}
			)
			defer b.Close()
			update := func(s resolver.State) {
				t.Helper()
				if err := b.UpdateClientConnState(balancer.ClientConnState{ResolverState: s}); err != nil {
					t.Fatal(err)
				}
			}
			update(state)
			for _, sc := range cc.created {
				if len(sc.addresses) == 2 {
					multi = sc
				}
				b.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Ready})
			}
			if multi == nil || len(cc.created) != 2 {
				t.Fatal("expected one SubConn per endpoint")
			}
			b.ResolverError(errors.New("temporary lookup error"))
			if cc.state.ConnectivityState != connectivity.Ready {
				t.Fatal("lost ready connection on lookup error")
			}
			if _, err := cc.state.Picker.Pick(balancer.PickInfo{}); err != nil {
				t.Fatal(err)
			}
			state.Endpoints[0].Addresses = []resolver.Address{{Addr: "backup"}, {Addr: "a"}}
			update(state)
			update(state) // An identical refresh must preserve the deferred reorder.
			if len(cc.created) != 2 || multi.closed {
				t.Fatal("address reorder replaced the connection")
			}
			if multi.addresses[0].Addr != "a" {
				t.Fatal("address reorder interrupted a ready connection")
			}
			b.UpdateSubConnState(multi, balancer.SubConnState{ConnectivityState: connectivity.Idle})
			if multi.addresses[0].Addr != "backup" {
				t.Fatal("address reorder did not update the dial order")
			}
			b.UpdateSubConnState(multi, balancer.SubConnState{ConnectivityState: connectivity.Ready})
			if builder.Name() == wrr.Name {
				var count int
				for range 100 {
					pick, err := cc.state.Picker.Pick(balancer.PickInfo{})
					if err != nil {
						t.Fatal(err)
					}
					if pick.SubConn == multi {
						count++
					}
				}
				if count != 75 {
					t.Fatalf("multi-address instance received %d picks, want 75", count)
				}
			}
			state.Endpoints[0].Addresses[0].Metadata = &md
			update(state)
			if multi.addresses[0].Metadata != &md {
				t.Fatal("metadata change did not reach the active SubConn")
			}
			update(resolver.State{})
			if _, err := cc.state.Picker.Pick(balancer.PickInfo{}); err == nil || !multi.closed {
				t.Fatal("retained explicitly removed backend")
			}
		})
	}
}

func TestAddressWeightIndependentOfOrder(t *testing.T) {
	var (
		multi *subConn
		cc    = &channel{}
		b     = (&wrr.Builder{}).Build(cc, balancer.BuildOptions{})
		x     = resolver.Address{Addr: "x", Attributes: attributes.New(wrr.WeightAttrKey, uint32(3))}
		y     = resolver.Address{Addr: "y"}
	)
	defer b.Close()
	for _, tt := range []struct {
		addresses []resolver.Address
		attrs     *attributes.Attributes
		want      int
	}{
		{[]resolver.Address{x, y}, nil, 75},
		{[]resolver.Address{y, x}, nil, 75},
		{[]resolver.Address{x, y}, attributes.New(wrr.WeightAttrKey, uint32(1)), 50},
		{[]resolver.Address{y, x}, attributes.New(wrr.WeightAttrKey, uint32(0)), 50},
	} {
		var (
			count int
			state = resolver.State{Endpoints: []resolver.Endpoint{
				{Addresses: tt.addresses, Attributes: tt.attrs},
				{Addresses: []resolver.Address{{Addr: "other"}}},
			}}
		)
		if err := b.UpdateClientConnState(balancer.ClientConnState{ResolverState: state}); err != nil {
			t.Fatal(err)
		}
		if multi == nil {
			for _, sc := range cc.created {
				if len(sc.addresses) == 2 {
					multi = sc
				}
				b.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Ready})
			}
		}
		for range 100 {
			pick, err := cc.state.Picker.Pick(balancer.PickInfo{})
			if err != nil {
				t.Fatal(err)
			}
			if pick.SubConn == multi {
				count++
			}
		}
		if count != tt.want {
			t.Fatalf("picked %d, want %d", count, tt.want)
		}
	}
}

func TestNonComparableMetadata(t *testing.T) {
	for _, builder := range []balancer.Builder{&random.Builder{}, &wrr.Builder{}, &ch.Builder{}} {
		t.Run(builder.Name(), func(t *testing.T) {
			var (
				cc    = &channel{}
				b     = builder.Build(cc, balancer.BuildOptions{})
				md    = metadata.Pairs("region", "east")
				state = resolver.State{Endpoints: []resolver.Endpoint{{Addresses: []resolver.Address{{Addr: "a"}}}}}
			)
			defer b.Close()
			for _, value := range []any{(*metadata.MD)(nil), md, md, &md, []int{1}, []int{2}, struct{ Data any }{Data: md}} {
				state.Endpoints[0].Addresses[0].Metadata = value
				if err := b.UpdateClientConnState(balancer.ClientConnState{ResolverState: state}); err != nil {
					t.Fatal(err)
				}
				if len(cc.created) != 1 {
					t.Fatal("replaced subchannel")
				}
				if state.Endpoints[0].Addresses[0].Metadata == nil {
					t.Fatal("mutated resolver data")
				}
				got := cc.created[0].addresses[0].Metadata
				if ptr, ok := value.(*metadata.MD); ok && ptr != nil {
					if got != &md {
						t.Fatal("lost transport metadata")
					}
				} else if got != nil {
					t.Fatalf("passed %T to grpc-go", got)
				}
			}
		})
	}
}

func TestSyncOwnsAndReusesAddressCopies(t *testing.T) {
	var (
		reconciler backend.Reconciler
		cse        balancer.ConnectivityStateEvaluator
		cc         = &channel{}
		routes     = make(map[balancer.SubConn]backend.Route)
		states     = make(map[balancer.SubConn]connectivity.State)
		input      = resolver.State{Addresses: []resolver.Address{{Addr: "a"}}}
	)
	reconciler.Sync(input, cc, routes, states, &cse)
	var (
		sc       = cc.created[0]
		original = routes[sc].Endpoint.Addresses
	)
	reconciler.Sync(input, cc, routes, states, &cse)
	if &original[0] != &routes[sc].Endpoint.Addresses[0] {
		t.Fatal("replaced identical address slice")
	}
	input.Addresses[0].BalancerAttributes = attributes.New(wrr.WeightAttrKey, uint32(2))
	reconciler.Sync(input, cc, routes, states, &cse)
	if original[0].BalancerAttributes != nil || routes[sc].Endpoint.Addresses[0].BalancerAttributes == nil {
		t.Fatal("lost new weight or mutated original state")
	}
	input.Addresses[0].Addr = "caller"
	sc.addresses[0].Addr = "transport"
	if routes[sc].Endpoint.Addresses[0].Addr != "a" || original[0].Addr != "a" {
		t.Fatal("borrowed caller or transport slice")
	}
}

type failingChannel struct {
	channel
	reject bool
}

func (c *failingChannel) NewSubConn(addrs []resolver.Address, opts balancer.NewSubConnOptions) (balancer.SubConn, error) {
	if c.reject {
		return nil, errors.ErrNotFoundEndpoint
	}
	return c.channel.NewSubConn(addrs, opts)
}

func TestFailedSubConnIsNotReplayed(t *testing.T) {
	for _, builder := range []balancer.Builder{&random.Builder{}, &wrr.Builder{}, &ch.Builder{}} {
		t.Run(builder.Name(), func(t *testing.T) {
			var (
				cc = &failingChannel{reject: true}
				lb = builder.Build(cc, balancer.BuildOptions{})
			)
			defer lb.Close()
			for _, addr := range []string{"failed", "live", "live"} {
				state := resolver.State{Addresses: []resolver.Address{{Addr: addr}, {Addr: addr}}}
				if err := lb.UpdateClientConnState(balancer.ClientConnState{ResolverState: state}); err != nil {
					t.Fatal(err)
				}
				cc.reject = false
			}
			if len(cc.created) != 1 || cc.created[0].addresses[0].Addr != "live" {
				t.Fatal("stale endpoint or duplicate connection after failed creation")
			}
		})
	}
}

func TestSyncFirstEndpointPerBatch(t *testing.T) {
	var (
		reconciler backend.Reconciler
		cse        balancer.ConnectivityStateEvaluator
		cc         = &channel{}
		routes     = make(map[balancer.SubConn]backend.Route)
		states     = make(map[balancer.SubConn]connectivity.State)
		a          = resolver.Endpoint{Addresses: []resolver.Address{{Addr: "a"}}, Attributes: attributes.New(wrr.WeightAttrKey, uint32(3))}
		b          = resolver.Endpoint{Addresses: a.Addresses, Attributes: attributes.New(wrr.WeightAttrKey, uint32(7))}
	)
	for i, tc := range []struct {
		state resolver.State
		want  *attributes.Attributes
	}{
		{resolver.State{Endpoints: []resolver.Endpoint{{}, a, b}, Addresses: []resolver.Address{{Addr: "ignored"}}}, a.Attributes},
		{resolver.State{Endpoints: []resolver.Endpoint{b, a}}, b.Attributes},
		{resolver.State{Addresses: []resolver.Address{{Addr: "a", BalancerAttributes: a.Attributes}, {Addr: "a", BalancerAttributes: b.Attributes}}}, a.Attributes},
	} {
		reconciler.Sync(tc.state, cc, routes, states, &cse)
		if len(cc.created) != 1 || routes[cc.created[0]].Endpoint.Attributes != tc.want {
			t.Fatalf("batch %d did not use the first matching endpoint", i)
		}
	}
}

func TestSyncReadyChanges(t *testing.T) {
	var (
		r      backend.Reconciler
		cse    balancer.ConnectivityStateEvaluator
		cc     = &channel{}
		routes = make(map[balancer.SubConn]backend.Route)
		states = make(map[balancer.SubConn]connectivity.State)
		ready  = resolver.Address{Addr: "a"}
		idle   = resolver.Address{Addr: "b"}
	)
	check := func(want backend.SyncResult, addresses ...resolver.Address) {
		t.Helper()
		got := r.Sync(resolver.State{Addresses: addresses}, cc, routes, states, &cse)
		if got != want {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	}
	check(backend.SyncResult{}, ready)
	backend.Transition(cc.created[0], connectivity.Ready, routes, states, &cse)
	check(backend.SyncResult{}, ready, idle)
	idle.BalancerAttributes = attributes.New(wrr.WeightAttrKey, uint32(3))
	check(backend.SyncResult{}, ready, idle)
	check(backend.SyncResult{}, ready)
	ready.BalancerAttributes = idle.BalancerAttributes
	check(backend.SyncResult{ReadyUpdated: true}, ready)
	check(backend.SyncResult{}, ready)
	check(backend.SyncResult{ReadyRemoved: true}, idle)
}
