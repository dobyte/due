package backend_test

import (
	"strconv"
	"testing"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/ch"
	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/random"
	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/wrr"
	"google.golang.org/grpc/attributes"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/resolver"
)

func pickerFixture(t testing.TB, builder balancer.Builder, n int) (*channel, balancer.Balancer, balancer.ClientConnState) {
	t.Helper()
	var (
		state balancer.ClientConnState
		cc    = &channel{}
		lb    = builder.Build(cc, balancer.BuildOptions{})
	)
	t.Cleanup(lb.Close)
	for i := range n {
		state.ResolverState.Addresses = append(state.ResolverState.Addresses, resolver.Address{Addr: "10.0.0." + strconv.Itoa(i+1) + ":8080"})
	}
	if err := lb.UpdateClientConnState(state); err != nil {
		t.Fatal(err)
	}
	for _, sc := range cc.created {
		lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Ready})
	}
	return cc, lb, state
}

func TestPickerReuseAndReplacement(t *testing.T) {
	for _, builder := range []balancer.Builder{&ch.Builder{}, &random.Builder{}, &wrr.Builder{}} {
		t.Run(builder.Name(), func(t *testing.T) {
			cc, lb, state := pickerFixture(t, builder, 2)
			var (
				before  = cc.state.Picker
				updates = cc.updates
			)
			first, err := before.Pick(balancer.PickInfo{})
			if err != nil {
				t.Fatal(err)
			}
			if err := lb.UpdateClientConnState(state); err != nil {
				t.Fatal(err)
			}
			lb.UpdateSubConnState(cc.created[0], balancer.SubConnState{ConnectivityState: connectivity.Ready})
			if cc.state.Picker != before || cc.updates != updates {
				t.Fatal("republished identical ready set")
			}
			if builder.Name() == wrr.Name {
				next, err := cc.state.Picker.Pick(balancer.PickInfo{})
				if err != nil || next.SubConn == first.SubConn {
					t.Fatal("equal-weight rotation was reset")
				}
			}
			lb.UpdateSubConnState(cc.created[0], balancer.SubConnState{ConnectivityState: connectivity.Connecting})
			before = cc.state.Picker
			updates = cc.updates
			lb.UpdateSubConnState(cc.created[0], balancer.SubConnState{ConnectivityState: connectivity.TransientFailure})
			if cc.state.Picker != before || cc.updates != updates {
				t.Fatal("non-ready transition changed picker")
			}
			pick, err := before.Pick(balancer.PickInfo{})
			if err != nil || pick.SubConn != cc.created[1] {
				t.Fatal("single ready connection not selected")
			}
			lb.UpdateSubConnState(cc.created[0], balancer.SubConnState{ConnectivityState: connectivity.Ready})
			if cc.state.Picker == before {
				t.Fatal("ready connection not restored")
			}
			if err := lb.UpdateClientConnState(balancer.ClientConnState{}); err != nil {
				t.Fatal(err)
			}
			if _, err := cc.state.Picker.Pick(balancer.PickInfo{}); err == nil {
				t.Fatal("removed connections still selectable")
			}
		})
	}
}

func BenchmarkPicker(b *testing.B) {
	for _, builder := range []balancer.Builder{&ch.Builder{}, &random.Builder{}, &wrr.Builder{}} {
		for _, n := range []int{1, 64} {
			b.Run(builder.Name()+"/"+strconv.Itoa(n), func(b *testing.B) {
				cc, lb, _ := pickerFixture(b, builder, n)
				info := balancer.PickInfo{FullMethodName: "/example.inventory.v1.InventoryService/GetUserInventory"}
				b.Run("Pick", func(b *testing.B) {
					for b.Loop() {
						cc.state.Picker.Pick(info)
					}
				})
				b.Run("Parallel", func(b *testing.B) {
					b.RunParallel(func(pb *testing.PB) {
						for pb.Next() {
							cc.state.Picker.Pick(info)
						}
					})
				})
				b.Run("Unchanged", func(b *testing.B) {
					for b.Loop() {
						lb.UpdateSubConnState(cc.created[0], balancer.SubConnState{ConnectivityState: connectivity.Ready})
					}
				})
			})
		}
	}
}

func BenchmarkMixedWeights(b *testing.B) {
	for _, n := range []int{8, 64, 256} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			cc, lb, state := pickerFixture(b, &wrr.Builder{}, n)
			for i := range state.ResolverState.Addresses {
				state.ResolverState.Addresses[i].BalancerAttributes = attributes.New(wrr.WeightAttrKey, uint32(i%4+1))
			}
			if err := lb.UpdateClientConnState(state); err != nil {
				b.Fatal(err)
			}
			b.Run("Pick", func(b *testing.B) {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						cc.state.Picker.Pick(balancer.PickInfo{})
					}
				})
			})
			b.Run("Repeat", func(b *testing.B) {
				for b.Loop() {
					if err := lb.UpdateClientConnState(state); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

func BenchmarkRingRecovery(b *testing.B) {
	for _, n := range []int{8, 64, 256} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			cc, lb, _ := pickerFixture(b, &ch.Builder{}, n)
			for b.Loop() {
				lb.UpdateSubConnState(cc.created[0], balancer.SubConnState{ConnectivityState: connectivity.Connecting})
				lb.UpdateSubConnState(cc.created[0], balancer.SubConnState{ConnectivityState: connectivity.Ready})
			}
		})
	}
	b.Run("All64", func(b *testing.B) {
		cc, lb, _ := pickerFixture(b, &ch.Builder{}, 64)
		for b.Loop() {
			b.StopTimer()
			for _, sc := range cc.created {
				lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Connecting})
			}
			b.StartTimer()
			for _, sc := range cc.created {
				lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Ready})
			}
		}
	})
}
