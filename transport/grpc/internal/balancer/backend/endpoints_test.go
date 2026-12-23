package backend_test

import (
	"testing"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/ch"
	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/random"
	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/wrr"
	"github.com/dobyte/due/v2/errors"
	"google.golang.org/grpc/attributes"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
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
