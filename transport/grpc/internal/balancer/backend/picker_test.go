package backend_test

import (
	"strconv"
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

func idleFixture(t testing.TB, builder balancer.Builder, n int) (*channel, balancer.Balancer, balancer.ClientConnState) {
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
	return cc, lb, state
}

func pickerFixture(t testing.TB, builder balancer.Builder, n int) (*channel, balancer.Balancer, balancer.ClientConnState) {
	t.Helper()
	cc, lb, state := idleFixture(t, builder, n)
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

func TestUnreadyPickerNotifications(t *testing.T) {
	for _, builder := range []balancer.Builder{&ch.Builder{}, &random.Builder{}, &wrr.Builder{}} {
		t.Run(builder.Name(), func(t *testing.T) {
			cc, lb, _ := idleFixture(t, builder, 1)
			var (
				sc      = cc.created[0]
				waiting = cc.state.Picker
				lookup  = errors.New("temporary lookup error")
				updates int
			)
			check := func(state connectivity.State, want error) {
				t.Helper()
				updates++
				got, err := cc.state.Picker.Pick(balancer.PickInfo{})
				if cc.updates != updates || cc.state.ConnectivityState != state || err != want || (err == nil && got.SubConn != sc) {
					t.Fatalf("update %d got %d, %v, %v, %v", updates, cc.updates, cc.state.ConnectivityState, got.SubConn, err)
				}
			}
			check(connectivity.Idle, balancer.ErrNoSubConnAvailable)
			for range 2 {
				lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Connecting})
				check(connectivity.Connecting, balancer.ErrNoSubConnAvailable)
				if cc.state.Picker != waiting {
					t.Fatal("replaced waiting picker")
				}
			}
			lb.ResolverError(lookup)
			check(connectivity.TransientFailure, lookup)
			lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Connecting})
			check(connectivity.Connecting, balancer.ErrNoSubConnAvailable)
			lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.TransientFailure})
			check(connectivity.TransientFailure, errors.ErrNotFoundEndpoint)
			lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: connectivity.Ready})
			check(connectivity.Ready, nil)
			if err := lb.UpdateClientConnState(balancer.ClientConnState{}); err != nil {
				t.Fatal(err)
			}
			check(connectivity.TransientFailure, errors.ErrNotFoundEndpoint)
		})
	}
}

func BenchmarkUnreadyTransitions(b *testing.B) {
	for _, builder := range []balancer.Builder{&ch.Builder{}, &random.Builder{}, &wrr.Builder{}} {
		b.Run(builder.Name(), func(b *testing.B) {
			cc, lb, _ := idleFixture(b, builder, 256)
			b.ReportAllocs()
			for b.Loop() {
				for _, state := range []connectivity.State{connectivity.Connecting, connectivity.TransientFailure} {
					for _, sc := range cc.created {
						lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: state})
					}
				}
			}
		})
	}
}

func BenchmarkEndpointRefresh(b *testing.B) {
	for _, n := range []int{256, 513, 2048} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			cc, lb, state := idleFixture(b, &random.Builder{}, n)
			lb.UpdateSubConnState(cc.created[0], balancer.SubConnState{ConnectivityState: connectivity.Ready})
			for _, addr := range state.ResolverState.Addresses {
				state.ResolverState.Endpoints = append(state.ResolverState.Endpoints, resolver.Endpoint{Addresses: []resolver.Address{addr}})
			}
			state.ResolverState.Addresses = nil
			b.ReportAllocs()
			for b.Loop() {
				if err := lb.UpdateClientConnState(state); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestReadyMembershipAcrossRefresh(t *testing.T) {
	for _, builder := range []balancer.Builder{&random.Builder{}, &wrr.Builder{}} {
		t.Run(builder.Name(), func(t *testing.T) {
			cc, lb, state := pickerFixture(t, builder, 4)
			var (
				keep    = cc.created[0]
				removed = cc.created[1]
				set     = func(sc *subConn, next connectivity.State) {
					lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: next})
				}
			)
			state.ResolverState.Addresses = []resolver.Address{keep.addresses[0], {Addr: "new"}}
			if err := lb.UpdateClientConnState(state); err != nil {
				t.Fatal(err)
			}
			added := cc.created[4]
			set(removed, connectivity.Ready)
			set(added, connectivity.Ready)
			set(added, connectivity.Ready)
			set(keep, connectivity.Shutdown)
			check := func() {
				t.Helper()
				pick, err := cc.state.Picker.Pick(balancer.PickInfo{})
				if err != nil || pick.SubConn != added {
					t.Fatalf("unexpected ready member %v, %v", pick.SubConn, err)
				}
			}
			check()
			set(added, connectivity.Connecting)
			if _, err := cc.state.Picker.Pick(balancer.PickInfo{}); err != balancer.ErrNoSubConnAvailable {
				t.Fatalf("unexpected wait error %v", err)
			}
			set(added, connectivity.Ready)
			check()
		})
	}
}

func BenchmarkReadyTransitions(b *testing.B) {
	for _, builder := range []balancer.Builder{&random.Builder{}, &wrr.Builder{}} {
		b.Run(builder.Name()+"/All", func(b *testing.B) {
			cc, lb, _ := idleFixture(b, builder, 256)
			b.ReportAllocs()
			for b.Loop() {
				for _, state := range []connectivity.State{connectivity.Ready, connectivity.Connecting} {
					for _, sc := range cc.created {
						lb.UpdateSubConnState(sc, balancer.SubConnState{ConnectivityState: state})
					}
				}
			}
		})
		b.Run(builder.Name()+"/Sparse", func(b *testing.B) {
			cc, lb, _ := idleFixture(b, builder, 2048)
			lb.UpdateSubConnState(cc.created[0], balancer.SubConnState{ConnectivityState: connectivity.Ready})
			b.ReportAllocs()
			for b.Loop() {
				lb.UpdateSubConnState(cc.created[1], balancer.SubConnState{ConnectivityState: connectivity.Ready})
				lb.UpdateSubConnState(cc.created[1], balancer.SubConnState{ConnectivityState: connectivity.Connecting})
			}
		})
	}
}

func BenchmarkReadyRefresh(b *testing.B) {
	for _, builder := range []balancer.Builder{&ch.Builder{}, &random.Builder{}, &wrr.Builder{}} {
		b.Run(builder.Name(), func(b *testing.B) {
			_, lb, state := pickerFixture(b, builder, 256)
			b.ReportAllocs()
			for b.Loop() {
				if err := lb.UpdateClientConnState(state); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
