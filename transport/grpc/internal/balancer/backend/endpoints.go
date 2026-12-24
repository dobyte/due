// Package backend reconciles resolver snapshots for the Due picking policies.
package backend

import (
	"reflect"
	"slices"
	"strings"

	"github.com/dobyte/due/v2/errors"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/balancer/base"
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

// Transition reports whether to publish a picker and the change in ready
// membership. A repeated unready notification can still require publication.
// The caller holds the balancer lock, as for Sync.
func Transition(
	sc balancer.SubConn,
	next connectivity.State,
	routes map[balancer.SubConn]Route,
	states map[balancer.SubConn]connectivity.State,
	cse *balancer.ConnectivityStateEvaluator,
) (publish bool, readyDelta int) {
	if _, ok := routes[sc]; !ok {
		return false, 0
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
		if next == connectivity.Ready {
			return true, 1
		}
		if old == connectivity.Ready {
			return true, -1
		}
	}
	return cse.CurrentState() != connectivity.Ready, 0
}

var (
	waitingPicker = base.NewErrPicker(balancer.ErrNoSubConnAvailable)
	failedPicker  = base.NewErrPicker(errors.ErrNotFoundEndpoint)
)

// UnreadyPicker returns nil only when at least one SubConn is ready.
// Keep fail-fast errors distinct from waiting for an idle or connecting backend.
func UnreadyPicker(state connectivity.State) balancer.Picker {
	switch state {
	case connectivity.Ready:
		return nil
	case connectivity.TransientFailure:
		return failedPicker
	default:
		return waitingPicker
	}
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
	pending map[string]int
}

const maxCachedEndpoints = 512

// SyncResult describes changes to existing ready members. Newly created
// connections enter Idle and cannot affect a ready picker until Transition.
type SyncResult struct {
	ReadyRemoved bool
	ReadyUpdated bool
}

// Sync keeps one SubConn and one picker entry per logical backend. The
// caller serializes changes to the connection and connectivity maps.
func (r *Reconciler) Sync(
	state resolver.State,
	cc balancer.ClientConn,
	conns map[balancer.SubConn]Route,
	states map[balancer.SubConn]connectivity.State,
	cse *balancer.ConnectivityStateEvaluator,
) SyncResult {
	state = TransportState(state)
	var (
		result  SyncResult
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
		pending = make(map[string]int, n)
	default:
		if pending == nil {
			pending = make(map[string]int, n)
			r.pending = pending
		}
		// Never reuse a key or snapshot index across updates, even on failure.
		defer clear(pending)
	}
	// Borrow addresses only during Sync. The first endpoint for each key wins.
	endpointAt := func(i int) resolver.Endpoint {
		if len(state.Endpoints) > 0 {
			return state.Endpoints[i]
		}
		return resolver.Endpoint{Addresses: state.Addresses[i : i+1 : i+1], Attributes: state.Addresses[i].BalancerAttributes}
	}
	for i := range n {
		ep := endpointAt(i)
		if len(ep.Addresses) == 0 {
			continue
		}
		key := identity(ep.Addresses)
		if _, ok := pending[key]; !ok {
			pending[key] = i
		}
	}
	for sc, route := range conns {
		if i, ok := pending[route.Key]; ok {
			ep := endpointAt(i)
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
			if states[sc] == connectivity.Ready {
				result.ReadyUpdated = true
			}
			route.Endpoint.Attributes = ep.Attributes
			conns[sc] = route
			continue
		}
		old := states[sc]
		if old == connectivity.Ready {
			result.ReadyRemoved = true
		}
		cse.RecordTransition(old, connectivity.Shutdown)
		sc.Shutdown()
		delete(conns, sc)
		delete(states, sc)
	}
	for key, i := range pending {
		ep := endpointAt(i)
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
	return result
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
