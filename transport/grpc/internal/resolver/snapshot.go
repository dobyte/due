package resolver

import (
	"slices"
	"strings"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc/attributes"
	"google.golang.org/grpc/resolver"
)

// Bound the extra history independently of the active resolver state.
// Larger lists still route normally through a full rebuild.
const (
	maxInstances = 4096
	maxServices  = 16384
	maxTextBytes = 1 << 20
)

// Instance is a projection of just the routing fields. The address and
// immutable weight attributes are shared across targets.
type Instance struct {
	ID       string
	State    string
	Services []string
	Address  string
	Weight   *attributes.Attributes
	endpoint string
	weight   uint32
}

// Snapshot belongs to the single discovery writer. Neither resolver retains
// its mutable slice or any registry-owned service list.
type Snapshot struct {
	rows      []Instance
	endpoints map[string]string
}

type Changes struct {
	Full     bool
	IDs      map[string]struct{}
	Services map[string]struct{}
}

// Apply replaces only affected entries. Caller holds the builder's write lock.
func Apply(states, next map[string]*resolver.State, keys map[string]struct{}) {
	for key := range keys {
		if state := next[key]; state != nil {
			states[key] = state
		} else {
			delete(states, key)
		}
	}
}

func cacheable(list []*registry.ServiceInstance) bool {
	if len(list) > maxInstances {
		return false
	}
	var (
		names int
		size  int
	)
	for _, s := range list {
		if s == nil {
			continue
		}
		names += len(s.Services)
		if names > maxServices {
			return false
		}
		size += len(s.ID) + len(s.Endpoint) + len(s.State)
		for _, name := range s.Services {
			size += len(name)
		}
		if size > maxTextBytes {
			return false
		}
	}
	return true
}

func (r Instance) matches(s *registry.ServiceInstance) bool {
	if s == nil {
		return r.endpoint == "" && r.Address == "" && len(r.Services) == 0 && r.ID == "" && r.State == ""
	}
	return r.endpoint == s.Endpoint && r.ID == s.ID && r.State == s.State && r.weight == uint32(max(1, s.Weight)) && slices.Equal(r.Services, s.Services)
}

// ParseInstances is the stateless full-update path for standalone resolvers.
func ParseInstances(list []*registry.ServiceInstance) []Instance {
	var (
		addresses = make(map[string]string, len(list))
		rows      = make([]Instance, len(list))
	)
	for i, item := range list {
		rows[i] = project(item, addresses, false)
	}
	return rows
}

func project(s *registry.ServiceInstance, addresses map[string]string, retain bool) Instance {
	if s == nil {
		return Instance{}
	}
	address, ok := addresses[s.Endpoint]
	if !ok {
		address, _ = InstanceAddress(s.Endpoint)
		addresses[s.Endpoint] = address
	}
	r := Instance{
		ID:       s.ID,
		State:    s.State,
		Services: s.Services,
		endpoint: s.Endpoint,
		Address:  address,
		weight:   uint32(max(1, s.Weight)),
	}
	if retain {
		r.ID = strings.Clone(r.ID)
		r.State = strings.Clone(r.State)
		r.endpoint = strings.Clone(r.endpoint)
		r.Address = strings.Clone(address)
		r.Services = slices.Clone(r.Services)
		for i, name := range r.Services {
			r.Services[i] = strings.Clone(name)
		}
	}
	if r.Address != "" && len(r.Services) > 0 {
		r.Weight = attributes.New(backend.WeightAttrKey, r.weight)
	}
	return r
}

// Update compares records in registry order. A moved or removed row
// invalidates both sides, including duplicate IDs and shared services.
func (s *Snapshot) Update(list []*registry.ServiceInstance) ([]Instance, Changes) {
	if !cacheable(list) {
		*s = Snapshot{}
		return ParseInstances(list), Changes{Full: true}
	}
	var (
		old     = s.rows
		next    = old
		changes = Changes{Full: old == nil}
		resize  = len(old) != len(list)
		reindex = resize || changes.Full
	)
	if reindex {
		next = make([]Instance, len(list))
	}
	if changes.Full {
		s.endpoints = make(map[string]string, len(list))
	}
	// Preserve a common suffix on insertion/removal even when indices shift.
	if resize {
		for len(list) > 0 && len(old) > 0 && old[len(old)-1].matches(list[len(list)-1]) {
			next[len(list)-1] = old[len(old)-1]
			old = old[:len(old)-1]
			list = list[:len(list)-1]
		}
	}
	for i, item := range list {
		var before Instance
		if i < len(old) {
			before = old[i]
		}
		if before.matches(item) {
			if resize {
				next[i] = before
			}
			continue
		}
		next[i] = project(item, s.endpoints, true)
		if !changes.Full {
			changes.mark(before, next[i])
		}
		if before.endpoint != next[i].endpoint {
			reindex = true
		}
	}
	for _, removed := range old[min(len(list), len(old)):] {
		changes.mark(removed, Instance{})
	}
	if reindex {
		// Drop retired endpoints and any borrowed keys used during parsing.
		clear(s.endpoints)
		for _, row := range next {
			s.endpoints[row.endpoint] = row.Address
		}
	}
	s.rows = next
	return next, changes
}

func (c *Changes) mark(a, b Instance) {
	if a.Address != b.Address || a.ID != b.ID {
		if c.IDs == nil {
			c.IDs = make(map[string]struct{})
		}
		c.IDs[a.ID] = struct{}{}
		c.IDs[b.ID] = struct{}{}
	}
	if a.Address == b.Address && a.State == b.State && a.weight == b.weight && slices.Equal(a.Services, b.Services) {
		return
	}
	if c.Services == nil {
		c.Services = make(map[string]struct{})
	}
	for _, name := range a.Services {
		c.Services[name] = struct{}{}
	}
	for _, name := range b.Services {
		c.Services[name] = struct{}{}
	}
}
