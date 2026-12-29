package dispatcher

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
)

type Route struct {
	eps1       []*serviceEndpoint          // All endpoints, including instances in the work state
	eps2       []*serviceEndpoint          // All endpoints, including instances in the busy state
	eps3       map[string]*serviceEndpoint // All endpoints, including instances in the work, busy and hang states
	route      registry.Route              // Route information
	group      string                      // Group the route belongs to
	counter    atomic.Uint64               // Round-robin counter
	wrOnce     sync.Once
	wr         *smoothWR
	shared     *sharedWR
	dispatcher *Dispatcher // Dispatcher
}

func newRoute(dispatcher *Dispatcher, group string, route registry.Route) *Route {
	r := &Route{
		eps1:       make([]*serviceEndpoint, 0),
		eps2:       make([]*serviceEndpoint, 0),
		eps3:       make(map[string]*serviceEndpoint),
		route:      route,
		group:      group,
		dispatcher: dispatcher,
	}

	return r
}

// ID returns the route ID.
func (r *Route) ID() int32 {
	return r.route.ID
}

// Group returns the group the route belongs to.
func (r *Route) Group() string {
	return r.group
}

// Internal reports whether the route is internal.
func (r *Route) Internal() bool {
	return r.route.Internal
}

// Stateful reports whether the route is stateful.
func (r *Route) Stateful() bool {
	return r.route.Stateful
}

// Authorized reports whether the route requires authorization.
func (r *Route) Authorized() bool {
	return r.route.Authorized
}

// FindEndpoint returns a service endpoint of the route. When insID is provided and non-empty, the
// endpoint is resolved directly; otherwise it is chosen according to the dispatcher's strategy.
func (r *Route) FindEndpoint(insID ...string) (*endpoint.Endpoint, error) {
	if len(insID) > 0 && insID[0] != "" {
		return r.directDispatch(insID[0])
	} else {
		switch r.dispatcher.dispatch {
		case cluster.RoundRobin:
			return r.roundRobinDispatch()
		case cluster.WeightedRoundRobin:
			return r.weightedRoundRobinDispatch()
		default:
			return r.randomDispatch()
		}
	}
}

// directDispatch resolves the endpoint of the instance identified by insID.
func (r *Route) directDispatch(insID string) (*endpoint.Endpoint, error) {
	sep, ok := r.eps3[insID]
	if !ok {
		return nil, errors.ErrNotFoundEndpoint
	}

	return sep.endpoint, nil
}

// randomDispatch picks an available endpoint at random.
func (r *Route) randomDispatch() (*endpoint.Endpoint, error) {
	eps := r.loadAvailableEndpoints()
	if len(eps) > 1 {
		return eps[rand.IntN(len(eps))].endpoint, nil
	}
	if len(eps) == 1 {
		return eps[0].endpoint, nil
	}
	return nil, errors.ErrNotFoundEndpoint
}

// roundRobinDispatch picks an available endpoint in round-robin order.
func (r *Route) roundRobinDispatch() (*endpoint.Endpoint, error) {
	eps := r.loadAvailableEndpoints()
	if len(eps) > 1 {
		return eps[(r.counter.Add(1)-1)%uint64(len(eps))].endpoint, nil
	}
	if len(eps) == 1 {
		return eps[0].endpoint, nil
	}
	return nil, errors.ErrNotFoundEndpoint
}

// weightedRoundRobinDispatch prepares one picker per immutable route snapshot.
func (r *Route) weightedRoundRobinDispatch() (*endpoint.Endpoint, error) {
	eps := r.loadAvailableEndpoints()
	switch len(eps) {
	case 0:
		return nil, errors.ErrNotFoundEndpoint
	case 1:
		return eps[0].endpoint, nil
	}

	r.wrOnce.Do(func() { r.wr = r.shared.picker(eps) })
	var (
		i int
		p = r.wr
	)
	if seq := p.seq; len(seq) > 0 {
		if p.total <= maxWRPeriod {
			return seq[(r.counter.Add(1)-1)%uint64(len(seq))].endpoint, nil
		}
		var (
			n     = uint64(len(seq))
			index = (r.counter.Add(1) - 1) % uint64(p.total)
		)
		// Avoid a second division when the round length is a power of two.
		if n&(n-1) == 0 {
			return seq[index&(n-1)].endpoint, nil
		}
		return seq[index%n].endpoint, nil
	}
	if p.pairWeight != 0 {
		// After t picks, endpoint zero has round(t*weight/total) picks,
		// with ties rounded up. Select it when the next step crosses a multiple.
		var (
			total = uint64(p.total)
			index = (r.counter.Add(1) - 1) % total
		)
		if (index*p.pairWeight+total/2)%total >= total-p.pairWeight {
			return eps[0].endpoint, nil
		}
		return eps[1].endpoint, nil
	}

	p.mu.Lock()
	i = p.next()
	p.mu.Unlock()
	return eps[i].endpoint, nil
}

// gcd returns the greatest common divisor of a and b.
func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}

	return a
}

// loadAvailableEndpoints returns the endpoints currently eligible to serve traffic.
func (r *Route) loadAvailableEndpoints() []*serviceEndpoint {
	switch {
	case len(r.eps1) > 0:
		return r.eps1
	case len(r.eps2) > 0:
		return r.eps2
	default:
		return nil
	}
}

// addServiceEndpoint adds a service endpoint to the route according to the instance state.
func (r *Route) addServiceEndpoint(se *serviceEndpoint) {
	switch se.state {
	case cluster.Work.String():
		r.eps1 = append(r.eps1, se)
	case cluster.Busy.String():
		r.eps2 = append(r.eps2, se)
	case cluster.Hang.String():
		// ignore
	default:
		return
	}

	r.eps3[se.insID] = se
}
