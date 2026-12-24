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
	// One lock protects membership and delivery scheduling, never gRPC calls.
	mu         sync.Mutex
	byTarget   map[string]map[*subscription]struct{}
	retry      map[*subscription]struct{}
	generation uint64
}

type subscription struct {
	owner   *Subscriptions
	cc      resolver.ClientConn
	current func() *resolver.State
	target  string
	sending bool
	dirty   bool
	closed  bool
	// Only the current sender touches the last batch and its delivery status.
	last      []resolver.Address
	delivered bool
}

// Watch registers before reading the first snapshot. The initial sender
// also drains any changes that arrive while gRPC is processing that read.
func (s *Subscriptions) Watch(target string, cc resolver.ClientConn, current func() *resolver.State) resolver.Resolver {
	r := &subscription{owner: s, target: target, cc: cc, current: current, sending: true}
	s.mu.Lock()
	if s.byTarget == nil {
		s.byTarget = make(map[string]map[*subscription]struct{})
	}
	if s.byTarget[target] == nil {
		s.byTarget[target] = make(map[*subscription]struct{})
	}
	s.byTarget[target][r] = struct{}{}
	s.mu.Unlock()
	r.send()
	return r
}

// Fixed delivers a literal address without subscribing to registry updates.
func Fixed(cc resolver.ClientConn, addr string) resolver.Resolver {
	r := &subscription{cc: cc}
	r.updateState(resolver.State{Addresses: []resolver.Address{{Addr: addr}}})
	return r
}

// Refresh schedules only changed targets and rejected deliveries. An update
// racing a rejected callback advances generation before the retry is indexed.
func (s *Subscriptions) Refresh(keys Updates) {
	batch := make([]*subscription, 0, 4)
	s.mu.Lock()
	s.generation++
	schedule := func(r *subscription) {
		if r.sending {
			r.dirty = true
			return
		}
		r.sending = true
		batch = append(batch, r)
	}
	// Intersect the smaller set with the larger one while holding mu.
	if len(s.byTarget) < len(keys) {
		for key, group := range s.byTarget {
			if _, ok := keys[key]; ok {
				for r := range group {
					schedule(r)
				}
			}
		}
	} else {
		for key := range keys {
			for r := range s.byTarget[key] {
				schedule(r)
			}
		}
	}
	for r := range s.retry {
		if !r.sending {
			schedule(r)
		}
	}
	clear(s.retry)
	s.mu.Unlock()
	for _, r := range batch {
		r.send()
	}
}

// Only one sender per connection calls gRPC, with no locks held across
// callbacks. Marking the sender idle and checking dirty must be atomic.
func (r *subscription) send() {
	s := r.owner
	s.mu.Lock()
	for !r.closed {
		r.dirty = false
		generation := s.generation
		s.mu.Unlock()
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

		s.mu.Lock()
		if !r.dirty && (r.delivered || generation == s.generation) {
			break
		}
	}
	r.sending = false
	if !r.closed && !r.delivered {
		if s.retry == nil {
			s.retry = make(map[*subscription]struct{})
		}
		s.retry[r] = struct{}{}
	}
	s.mu.Unlock()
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
	s := r.owner
	s.mu.Lock()
	r.closed = true
	delete(s.retry, r)
	group := s.byTarget[r.target]
	delete(group, r)
	if len(group) == 0 {
		delete(s.byTarget, r.target)
	}
	s.mu.Unlock()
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
