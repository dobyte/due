package resolver

import (
	"iter"
	"slices"
	"strings"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc/attributes"
)

// Bound the extra history independently of the active resolver state.
// Overflow rows still participate in ordered comparison against live routes.
const (
	maxInstances = 4096
	maxServices  = 16384
	maxTextBytes = 1 << 20
)

// Attributes are immutable. Share only the common weights, without
// growing a cache for arbitrary registry values.
var commonWeights = func() (weights [16]*attributes.Attributes) {
	for i := range weights {
		weights[i] = attributes.New(backend.WeightAttrKey, uint32(i+1))
	}
	return weights
}()

func weightAttributes(weight uint32) *attributes.Attributes {
	if weight >= 1 && weight <= uint32(len(commonWeights)) {
		return commonWeights[weight-1]
	}
	return attributes.New(backend.WeightAttrKey, weight)
}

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
	overflow  bool
	endpoints map[string]string
}

// Overflow records live for just this update. The position preserves order
// even if a single record in the middle exceeds the service or text budget.
type overflowRow struct {
	position int
	row      Instance
}

type Changes struct {
	overflow []overflowRow
	Full     bool
	IDs      map[string]struct{}
	Services map[string]struct{}
}

// instances joins the retained and transient portions without copying the
// entire prefix when one row spills. The builders consume both synchronously.
func (c Changes) instances(rows []Instance) iter.Seq[*Instance] {
	return func(yield func(*Instance) bool) {
		extra := c.overflow
		for i := range rows {
			row := &rows[i]
			if len(extra) > 0 && extra[0].position == i {
				row = &extra[0].row
				extra = extra[1:]
			}
			if !yield(row) {
				return
			}
		}
		for i := range extra {
			if !yield(&extra[i].row) {
				return
			}
		}
	}
}

// A budget is charged only for retained rows. Oversized records bypass
// history without evicting smaller records later in the same snapshot.
type budget struct {
	names int
	text  int
}

func (b *budget) admit(s *registry.ServiceInstance) bool {
	if s == nil {
		return true
	}
	if len(s.Services) > maxServices-b.names {
		return false
	}
	size := len(s.ID) + len(s.Endpoint) + len(s.State)
	for _, name := range s.Services {
		size += len(name)
	}
	if size > maxTextBytes-b.text {
		return false
	}
	b.names += len(s.Services)
	b.text += size
	return true
}

func (r *Instance) matches(s *registry.ServiceInstance) bool {
	if s == nil {
		return r.endpoint == "" && r.Address == "" && len(r.Services) == 0 && r.ID == "" && r.State == ""
	}
	return r.endpoint == s.Endpoint && r.ID == s.ID && r.State == s.State && r.weight == uint32(max(1, s.Weight)) && slices.Equal(r.Services, s.Services)
}

type projection uint8

const (
	standalone projection = iota
	retained
	overflow
)

// ParseInstances is the stateless full-update path for standalone resolvers.
func ParseInstances(list []*registry.ServiceInstance) []Instance {
	var (
		addresses = make(map[string]string, len(list))
		rows      = make([]Instance, len(list))
	)
	for i, item := range list {
		rows[i] = project(item, addresses, nil, standalone)
	}
	return rows
}

// Look in both caches, but never add an overflow endpoint to retained history.
func project(s *registry.ServiceInstance, addresses, fallback map[string]string, mode projection) Instance {
	if s == nil {
		return Instance{}
	}
	address, ok := addresses[s.Endpoint]
	if !ok {
		address, ok = fallback[s.Endpoint]
		if !ok {
			address, _ = InstanceAddress(s.Endpoint)
		}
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
	if mode == retained {
		r.ID = strings.Clone(r.ID)
		r.State = strings.Clone(r.State)
		r.endpoint = strings.Clone(r.endpoint)
		r.Address = strings.Clone(address)
		r.Services = slices.Clone(r.Services)
		for i, name := range r.Services {
			r.Services[i] = strings.Clone(name)
		}
	}
	// Most overflow rows only participate in comparison. Materialize uncommon
	// weights in the publication pass only if their route actually changes.
	if r.Address != "" && len(r.Services) > 0 && (mode != overflow || r.weight <= uint32(len(commonWeights))) {
		r.Weight = weightAttributes(r.weight)
	}
	return r
}

// Reuse only fields owned by the previous snapshot. A moved instance may
// also have changed state or weight, even when its identity is unchanged.
func (r Instance) refresh(item *registry.ServiceInstance, addresses, transient map[string]string) Instance {
	if item == nil {
		return Instance{}
	}
	if r.ID != item.ID || r.endpoint != item.Endpoint || !slices.Equal(r.Services, item.Services) {
		return project(item, addresses, transient, retained)
	}
	if r.State != item.State {
		r.State = strings.Clone(item.State)
	}
	if weight := uint32(max(1, item.Weight)); r.weight != weight {
		r.weight = weight
		if r.Address != "" && len(r.Services) > 0 {
			r.Weight = weightAttributes(weight)
		}
	}
	return r
}

type identity struct{ id, endpoint string }

// Only the snapshot writer owns these rows. Leave some room for incremental
// growth, but release the array when fewer than a quarter of the slots remain.
func resizeRows(old []Instance, n int) []Instance {
	if old == nil || n*4 < cap(old) {
		return make([]Instance, n)
	}
	if n <= cap(old) {
		return old[:n]
	}
	return make([]Instance, n, min(maxInstances, max(n, cap(old)+cap(old)/4)))
}

// Update reuses positional matches first. On moves, look up an immutable
// projection by identity and verify every field before reusing it. Duplicate
// identities can miss the cache but never change multiplicity or order.
func (s *Snapshot) Update(list []*registry.ServiceInstance) ([]Instance, Changes) {
	var (
		suffix    []Instance
		limit     budget
		moved     map[identity]Instance
		transient map[string]string
		old       = s.rows
		n         = min(len(list), maxInstances)
		changes   = Changes{Full: old == nil || s.overflow}
		resize    = len(old) != n
		reindex   = resize || old == nil
		next      = old
	)
	if reindex {
		next = resizeRows(old, n)
	}
	// On an insertion or removal, preserve an unchanged suffix without
	// indexing shifted rows. Charge it to the same retention budget.
	if resize && !changes.Full && len(list) == n {
		for len(old) > 0 && len(list) > 0 {
			item := list[len(list)-1]
			if !old[len(old)-1].matches(item) || !limit.admit(item) {
				break
			}
			old = old[:len(old)-1]
			list = list[:len(list)-1]
		}
		suffix = s.rows[len(old):]
		// Move right before the enlarged prefix overwrites the old suffix.
		if n > len(s.rows) {
			copy(next[n-len(suffix):], suffix)
		}
	}
	if s.endpoints == nil {
		s.endpoints = make(map[string]string, n)
	}
	for i, item := range list {
		if i >= n || !limit.admit(item) {
			if transient == nil {
				changes.Full = true
				// The tail always spills. Cap the hint for large batches of duplicate endpoints.
				transient = make(map[string]string, min(maxInstances, max(0, len(list)-n)))
				changes.overflow = make([]overflowRow, 0, max(1, len(list)-n))
			}
			if i < n {
				next[i] = Instance{}
				reindex = true
			}
			row := project(item, transient, s.endpoints, overflow)
			changes.overflow = append(changes.overflow, overflowRow{position: i, row: row})
			continue
		}
		var before Instance
		if i < len(old) {
			if old[i].matches(item) {
				if resize {
					next[i] = old[i]
				}
				continue
			}
			before = old[i]
		}
		previous := before
		if item != nil && (before.ID != item.ID || before.endpoint != item.Endpoint) {
			if moved == nil && i < len(old) {
				moved = movedRows(old, list)
				if len(moved) > len(old)/2 {
					changes.Full = true
				}
			}
			if moved != nil {
				previous = moved[identity{item.ID, item.Endpoint}]
			}
		}
		after := previous.refresh(item, s.endpoints, transient)
		if !changes.Full {
			changes.mark(before, after)
		}
		if before.endpoint != after.endpoint {
			reindex = true
		}
		next[i] = after
	}
	if !changes.Full {
		for _, removed := range old[min(len(list), len(old)):] {
			changes.mark(removed, Instance{})
		}
	}
	if n < len(s.rows) {
		// Move left only after recording the removed rows. The two slices
		// may overlap, and stale references must not survive a later grow.
		copy(next[n-len(suffix):], suffix)
		clear(s.rows[n:])
	}
	if reindex {
		clear(s.endpoints)
		for _, row := range next {
			s.endpoints[row.endpoint] = row.Address
		}
	}
	s.rows = next
	s.overflow = len(changes.overflow) > 0
	return next, changes
}

// Only index displaced identities. A swap in a large list should not require
// a second copy of the whole cache. Size large permutations in advance.
func movedRows(old []Instance, list []*registry.ServiceInstance) map[identity]Instance {
	displaced := func(i int) bool {
		return i >= len(list) || list[i] == nil || old[i].ID != list[i].ID || old[i].endpoint != list[i].Endpoint
	}
	var count int
	for i := range old {
		if displaced(i) {
			count++
		}
	}
	moved := make(map[identity]Instance, count)
	for i := range old {
		if displaced(i) {
			r := old[i]
			moved[identity{r.ID, r.endpoint}] = r
		}
	}
	return moved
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
