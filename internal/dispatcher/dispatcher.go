package dispatcher

import (
	"sync/atomic"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/registry"
)

type serviceEndpoint struct {
	insID    string
	state    string
	endpoint *endpoint.Endpoint
	weight   int
}

type Dispatcher struct {
	dispatch  cluster.Dispatch
	routes    atomic.Value
	events    atomic.Value
	endpoints atomic.Value
}

func NewDispatcher(dispatch cluster.Dispatch) *Dispatcher {
	return &Dispatcher{dispatch: dispatch}
}

// FindEndpoint returns the endpoint of the service instance identified by insID.
func (d *Dispatcher) FindEndpoint(insID string) (*endpoint.Endpoint, error) {
	if endpoints, ok := d.endpoints.Load().(map[string]*endpoint.Endpoint); ok {
		if ep, ok := endpoints[insID]; ok {
			return ep, nil
		}
	}

	return nil, errors.ErrNotFoundEndpoint
}

// Endpoints returns all endpoints keyed by instance ID.
func (d *Dispatcher) Endpoints() map[string]*endpoint.Endpoint {
	if endpoints, ok := d.endpoints.Load().(map[string]*endpoint.Endpoint); ok {
		return endpoints
	}

	return nil
}

// VisitEndpoints iterates over all service endpoints, stopping early when fn returns false.
func (d *Dispatcher) VisitEndpoints(fn func(insID string, ep *endpoint.Endpoint) bool) {
	if endpoints, ok := d.endpoints.Load().(map[string]*endpoint.Endpoint); ok {
		for insID, ep := range endpoints {
			if !fn(insID, ep) {
				break
			}
		}
	}
}

// FindRoute returns the node route identified by route.
func (d *Dispatcher) FindRoute(route int32) (*Route, error) {
	if routes, ok := d.routes.Load().(map[int32]*Route); ok {
		if r, ok := routes[route]; ok {
			return r, nil
		}
	}

	return nil, errors.ErrNotFoundRoute
}

// FindEvent returns the node event identified by event.
func (d *Dispatcher) FindEvent(event int) (*Event, error) {
	if events, ok := d.events.Load().(map[int]*Event); ok {
		if e, ok := events[event]; ok {
			return e, nil
		}
	}

	return nil, errors.ErrNotFoundEvent
}

// ReplaceServices rebuilds the routing table from the given service instances. It replaces the
// routes, events and endpoints in use; instances whose endpoint cannot be parsed are skipped.
func (d *Dispatcher) ReplaceServices(services ...*registry.ServiceInstance) {
	var (
		common          routeSet
		uniform, groups = routeLayout(services)
		routes          = make(map[int32]*Route, len(services))
		events          = make(map[int]*Event, len(services))
		endpoints       = make(map[string]*endpoint.Endpoint, len(services))
	)

	for _, service := range services {
		ep, err := endpoint.ParseEndpoint(service.Endpoint)
		if err != nil {
			log.Errorf("service endpoint parse failed, insID: %s kind: %s name: %s alias: %s endpoint: %s err: %v",
				service.ID, service.Kind, service.Name, service.Alias, service.Endpoint, err)
			continue
		}

		endpoints[service.ID] = ep
		if len(service.Routes) == 0 && len(service.Events) == 0 {
			continue
		}

		// Share only within this immutable service snapshot.
		se := &serviceEndpoint{
			insID:    service.ID,
			state:    service.State,
			endpoint: ep,
			weight:   service.Weight,
		}

		switch {
		case len(service.Routes) == 0:
			// Event-only instances have no route membership.
		case uniform:
			common.add(d, routes, service, se)
		case groups != nil:
			groups[service.Routes[0].ID].set.add(d, routes, service, se)
		default:
			for _, item := range service.Routes {
				route, ok := routes[item.ID]
				if !ok {
					route = newRoute(d, service.Alias, item)
					routes[item.ID] = route
				}
				route.addServiceEndpoint(se)
			}
		}

		for _, evt := range service.Events {
			event, ok := events[evt]
			if !ok {
				event = newEvent(evt)
				events[evt] = event
			}
			event.addServiceEndpoint(se)
		}
	}

	if uniform || groups != nil {
		// Counters and mutable WRR scores remain private to each route.
		for id, r := range routes {
			shared := common.index
			if groups != nil {
				shared = groups[id].set.index
			}
			r.eps1, r.eps2, r.eps3 = shared.eps1, shared.eps2, shared.eps3
		}
	}
	d.routes.Store(routes)
	d.events.Store(events)
	d.endpoints.Store(endpoints)
}

// routeLayout first checks for identical ID sets with a single generation
// counter per ID. A mixed snapshot can still have disjoint groups.
func routeLayout(services []*registry.ServiceInstance) (bool, map[int32]routeMembership) {
	if len(services) < 2 {
		return false, nil
	}
	if len(services[0].Routes) < 2 {
		return false, disjointRouteSets(services)
	}
	var (
		seen map[int32]int
		size = len(services[0].Routes)
	)
	for _, service := range services[1:] {
		if len(service.Routes) != size {
			return false, disjointRouteSets(services)
		}
	}
	seen = make(map[int32]int, size)
	for i, service := range services {
		for j, r := range service.Routes {
			if seen[r.ID] != i {
				// A matched prefix or an ID shared with an earlier instance
				// proves overlap. Don't allocate a second map in that case.
				if j > 0 {
					return false, nil
				}
				for _, other := range service.Routes[1:] {
					if seen[other.ID] != 0 {
						return false, nil
					}
				}
				return false, disjointRouteSets(services)
			}
			seen[r.ID] = i + 1
		}
	}
	return true, nil
}

// A routeSet accumulates endpoints in instance order for one exact set of IDs.
type routeSet struct {
	size  int
	index *Route
}

func (s *routeSet) add(d *Dispatcher, routes map[int32]*Route, service *registry.ServiceInstance, se *serviceEndpoint) {
	if s.index == nil {
		// The first valid instance defines each route's own metadata.
		s.index = newRoute(d, service.Alias, service.Routes[0])
		if d.dispatch == cluster.WeightedRoundRobin && len(service.Routes) > 1 {
			s.index.shared = &sharedWR{}
		}
		routes[s.index.ID()] = s.index
		for _, item := range service.Routes[1:] {
			routes[item.ID] = &Route{dispatcher: d, route: item, group: service.Alias, shared: s.index.shared}
		}
	}
	s.index.addServiceEndpoint(se)
}

type routeMembership struct {
	set  *routeSet
	seen int // Last instance index plus one, to reject duplicate IDs.
}

// disjointRouteSets accepts only equal or disjoint sets. A partial overlap
// requires ordinary insertion, even when the service aliases match.
func disjointRouteSets(services []*registry.ServiceInstance) map[int32]routeMembership {
	if len(services) < 2 {
		return nil
	}
	var (
		largest int
		groups  map[int32]routeMembership
	)
	for _, service := range services {
		largest = max(largest, len(service.Routes))
	}
	if largest < 2 {
		return nil
	}
	groups = make(map[int32]routeMembership, largest)
	for i, service := range services {
		var (
			set *routeSet
			ids = service.Routes
		)
		if len(ids) == 0 {
			continue
		}
		set = groups[ids[0].ID].set
		if set == nil {
			set = &routeSet{size: len(ids)}
			for _, r := range ids {
				if groups[r.ID].set != nil {
					return nil
				}
				groups[r.ID] = routeMembership{set: set, seen: i + 1}
			}
			continue
		}
		if set.size != len(ids) {
			return nil
		}
		for _, r := range ids {
			member := groups[r.ID]
			if member.set != set || member.seen == i+1 {
				return nil
			}
			member.seen = i + 1
			groups[r.ID] = member
		}
	}
	return groups
}
