package resolver

import (
	"slices"
	"sync"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/resolver"
)

// Subscriptions tracks each connection separately, including overlapping
// connections to the same service or instance during reconnects.
type Subscriptions struct {
	active sync.Map // *subscription -> struct{}
}

type subscription struct {
	owner   *Subscriptions
	cc      resolver.ClientConn
	current func() *resolver.State
	mu      sync.Mutex
	sending bool
	dirty   bool
	closed  bool
	// Only the current sender touches the last batch and its delivery status.
	last      []resolver.Address
	delivered bool
}

// Watch registers before reading the first snapshot. The initial sender
// also drains any changes that arrive while gRPC is processing that read.
func (s *Subscriptions) Watch(cc resolver.ClientConn, current func() *resolver.State) resolver.Resolver {
	r := &subscription{owner: s, cc: cc, current: current, sending: true}
	s.active.Store(r, struct{}{})
	r.send()
	return r
}

// Fixed delivers a literal address without subscribing to registry updates.
func Fixed(cc resolver.ClientConn, addr string) resolver.Resolver {
	r := &subscription{cc: cc}
	r.updateState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
	return r
}

// Refresh invalidates current reads. Concurrent notifications coalesce and
// always re-read the builder's latest snapshot instead of replaying an old one.
func (s *Subscriptions) Refresh() {
	s.active.Range(func(key, _ any) bool {
		r := key.(*subscription)
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return true
		}
		if r.sending {
			r.dirty = true
			r.mu.Unlock()
			return true
		}
		r.sending = true
		r.mu.Unlock()
		r.send()
		return true
	})
}

// Only one sender per connection calls gRPC, with no locks held across
// callbacks. Marking the sender idle and checking dirty must be atomic.
func (r *subscription) send() {
	for {
		var addresses []resolver.Address
		if current := r.current(); current != nil {
			addresses = current.Addresses
		}
		// Due resolvers publish only ordered addresses. Keep their immutable
		// snapshot, not the slice handed to grpc-go. Retry rejected updates.
		if !r.delivered || !sameAddresses(r.last, addresses) {
			r.delivered = r.updateState(resolver.State{Addresses: slices.Clone(addresses)})
			r.last = addresses
		}

		r.mu.Lock()
		if r.closed || !r.dirty {
			r.sending = false
			r.mu.Unlock()
			return
		}
		r.dirty = false
		r.mu.Unlock()
	}
}

// States are immutable. Most targets keep the same slice across updates.
func sameAddresses(a, b []resolver.Address) bool {
	if len(a) != len(b) {
		return false
	}
	return len(a) == 0 || &a[0] == &b[0] || slices.EqualFunc(a, b, resolver.Address.Equal)
}

func (r *subscription) ResolveNow(resolver.ResolveNowOptions) {}

func (r *subscription) Close() {
	if r.owner == nil {
		return
	}
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.owner.active.Delete(r)
}

func (r *subscription) updateState(state resolver.State) bool {
	if err := r.cc.UpdateState(state); err != nil {
		r.cc.ReportError(err)
		if !(len(state.Addresses) == 0 && errors.Is(err, balancer.ErrBadResolverState)) {
			log.Warnf("update client conn state failed: %v", err)
		}
		return false
	}
	return true
}
