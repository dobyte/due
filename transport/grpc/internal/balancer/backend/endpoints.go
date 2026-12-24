// Package backend reconciles resolver snapshots for the Due picking policies.
package backend

import (
	"reflect"
	"slices"
	"strings"

	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/resolver"
)

// WeightAttrKey is shared with the discovery resolver and weighted picker.
const WeightAttrKey = "weight"

// Route separates the stable ring key and picker metadata from the ordered
// addresses last supplied to the transport.
type Route struct {
	Key       string
	Endpoint  resolver.Endpoint
	reordered bool
}

// Transition applies a SubConn update and reports whether a picker update
// is needed. While Ready, only entering or leaving the ready set matters.
// The caller holds the balancer lock, as for Sync.
func Transition(
	sc balancer.SubConn,
	next connectivity.State,
	routes map[balancer.SubConn]Route,
	states map[balancer.SubConn]connectivity.State,
	cse *balancer.ConnectivityStateEvaluator,
) bool {
	if _, ok := routes[sc]; !ok {
		return false
	}
	old := states[sc]
	states[sc] = next
	switch next {
	case connectivity.Idle:
		Connect(sc, routes)
	case connectivity.Shutdown:
		delete(routes, sc)
		delete(states, sc)
	}
	if old != next {
		cse.RecordTransition(old, next)
	}
	return cse.CurrentState() != connectivity.Ready || (old == connectivity.Ready) != (next == connectivity.Ready)
}

// ReadyCount counts the members eligible for a picker.
func ReadyCount(states map[balancer.SubConn]connectivity.State) int {
	var n int
	for _, state := range states {
		if state == connectivity.Ready {
			n++
		}
	}
	return n
}

// Reconciler owns temporary storage under its balancer's lock. Large
// snapshots still process all endpoints but do not set a permanent high-water mark.
type Reconciler struct {
	pending map[string]resolver.Endpoint
}

const maxCachedEndpoints = 512

// Sync keeps one SubConn and one picker entry per logical backend. The
// caller serializes changes to the connection and connectivity maps.
func (r *Reconciler) Sync(
	state resolver.State,
	cc balancer.ClientConn,
	conns map[balancer.SubConn]Route,
	states map[balancer.SubConn]connectivity.State,
	cse *balancer.ConnectivityStateEvaluator,
) {
	state = TransportState(state)
	var (
		n       = len(state.Endpoints)
		pending = r.pending
	)
	if n == 0 {
		n = len(state.Addresses)
	}
	switch {
	case n == 0:
		r.pending = nil
		pending = nil
	case n > maxCachedEndpoints:
		pending = make(map[string]resolver.Endpoint, n)
	default:
		if pending == nil {
			pending = make(map[string]resolver.Endpoint, n)
			r.pending = pending
		}
		// Release borrowed slices even when a SubConn cannot be created.
		defer clear(pending)
	}
	add := func(ep resolver.Endpoint) {
		if len(ep.Addresses) == 0 {
			return
		}
		key := identity(ep.Addresses)
		if _, ok := pending[key]; !ok {
			pending[key] = ep
		}
	}
	if len(state.Endpoints) > 0 {
		for _, ep := range state.Endpoints {
			add(ep)
		}
	} else {
		// Borrow only until Sync returns. Retained and SDK slices are independent.
		for i, addr := range state.Addresses {
			add(resolver.Endpoint{Addresses: state.Addresses[i : i+1 : i+1], Attributes: addr.BalancerAttributes})
		}
	}
	for sc, route := range conns {
		if ep, ok := pending[route.Key]; ok {
			delete(pending, route.Key)
			if slices.Equal(route.Endpoint.Addresses, ep.Addresses) {
				if route.Endpoint.Attributes == ep.Attributes {
					continue
				}
			} else {
				if !slices.EqualFunc(route.Endpoint.Addresses, ep.Addresses, sameTransport) {
					// Even a pure reorder can make grpc-go drain a healthy
					// transport. Apply the new priority on its next dial.
					route.reordered = states[sc] == connectivity.Ready && sameSet(route.Endpoint.Addresses, ep.Addresses)
					if !route.reordered {
						sc.UpdateAddresses(slices.Clone(ep.Addresses))
					}
				}
				route.Endpoint.Addresses = slices.Clone(ep.Addresses)
			}
			route.Endpoint.Attributes = ep.Attributes
			conns[sc] = route
			continue
		}
		cse.RecordTransition(states[sc], connectivity.Shutdown)
		sc.Shutdown()
		delete(conns, sc)
		delete(states, sc)
	}
	for key, ep := range pending {
		// gRPC tries the addresses of a SubConn in sequence on connection failure.
		sc, err := cc.NewSubConn(slices.Clone(ep.Addresses), balancer.NewSubConnOptions{})
		if err != nil {
			continue
		}
		ep.Addresses = slices.Clone(ep.Addresses)
		conns[sc] = Route{Key: key, Endpoint: ep}
		states[sc] = connectivity.Idle
		cse.RecordTransition(connectivity.Shutdown, connectivity.Idle)
		sc.Connect()
	}
}

// Keep the original ring keys for single-address Due instances. An address
// reorder must not move a multi-address instance on the hash ring.
func identity(addrs []resolver.Address) string {
	if len(addrs) == 1 && addrs[0].ServerName == "" {
		return addrs[0].Addr
	}
	keys := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		keys = append(keys, addr.Addr+"\x00"+addr.ServerName)
	}
	slices.Sort(keys)
	return strings.Join(keys, "\x00")
}

// Connect applies any deferred address priority change while the SubConn is idle.
func Connect(sc balancer.SubConn, routes map[balancer.SubConn]Route) {
	if route := routes[sc]; route.reordered {
		sc.UpdateAddresses(slices.Clone(route.Endpoint.Addresses))
		route.reordered = false
		routes[sc] = route
	}
	sc.Connect()
}

// Called only for the same logical backend with a changed address sequence.
func sameSet(old, next []resolver.Address) bool {
	remaining := slices.Clone(old)
	for _, a := range next {
		i := slices.IndexFunc(remaining, func(b resolver.Address) bool { return sameTransport(a, b) })
		if i < 0 {
			return false
		}
		remaining = slices.Delete(remaining, i, i+1)
	}
	return len(remaining) == 0
}

// TransportState drops metadata that grpc-go cannot compare or safely
// dereference. Never modify the resolver's snapshot or promote map values
// to outgoing headers. The normal path shares the original slices.
func TransportState(state resolver.State) resolver.State {
	var copied bool
	state.Addresses, _ = cleanAddresses(state.Addresses)
	for i, ep := range state.Endpoints {
		addrs, changed := cleanAddresses(ep.Addresses)
		if !changed {
			continue
		}
		if !copied {
			state.Endpoints = slices.Clone(state.Endpoints)
			copied = true
		}
		state.Endpoints[i].Addresses = addrs
	}
	return state
}

func cleanAddresses(addrs []resolver.Address) ([]resolver.Address, bool) {
	var copied bool
	for i, addr := range addrs {
		if addr.Metadata == nil {
			continue
		}
		// grpc-go type-asserts *metadata.MD and immediately dereferences it.
		if md, ok := addr.Metadata.(*metadata.MD); ok {
			if md != nil {
				continue
			}
		} else if reflect.ValueOf(addr.Metadata).Comparable() {
			continue
		}
		if !copied {
			addrs = slices.Clone(addrs)
			copied = true
		}
		addrs[i].Metadata = nil
	}
	return addrs, copied
}

// Legacy Due resolvers put the weight in Attributes. Ignore just that
// field when comparing transport data, retaining all other handshake inputs.
func sameTransport(a, b resolver.Address) bool {
	if a.Addr != b.Addr || a.ServerName != b.ServerName || a.Metadata != b.Metadata {
		return false
	}
	if a.Attributes.Equal(b.Attributes) {
		return true
	}
	return a.Attributes.WithValue(WeightAttrKey, uint32(0)).Equal(b.Attributes.WithValue(WeightAttrKey, uint32(0)))
}
