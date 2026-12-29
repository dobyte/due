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
	endpoints endpointIndex
}

// The index counts retained rows, not unique IDs. Different IDs and even
// duplicate instances may share a single endpoint. Only owned strings enter it.
type endpointIndex map[string]endpointEntry

type endpointEntry struct {
	address string
	refs    int
}

func (idx endpointIndex) add(row *Instance) {
	if row.endpoint == "" {
		return
	}
	e := idx[row.endpoint]
	idx[row.endpoint] = endpointEntry{address: row.Address, refs: e.refs + 1}
}

func (idx endpointIndex) remove(key string) {
	if key == "" {
		return
	}
	e := idx[key]
	if e.refs == 1 {
		delete(idx, key)
		return
	}
	e.refs--
	idx[key] = e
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
		if item == nil {
			continue
		}
		address, ok := addresses[item.Endpoint]
		if !ok {
			address, _ = InstanceAddress(item.Endpoint)
			addresses[item.Endpoint] = address
		}
		rows[i] = project(item, address, standalone)
	}
	return rows
}

// A batch can read both indexes. Only the current update holds borrowed
// overflow strings. Ordinary IPv4 rows need no per-endpoint scratch map.
type batchAddresses struct {
	retained  endpointIndex
	transient map[string]string
}

func (a *batchAddresses) resolve(raw string, mode projection) string {
	if mode == overflow {
		if address, ok := ipv4Address(raw); ok {
			return address
		}
	}
	if entry, ok := a.retained[raw]; ok {
		return entry.address
	}
	if address, ok := a.transient[raw]; ok {
		return address
	}
	if mode == retained {
		address, _ := InstanceAddress(raw)
		return address
	}
	address, _ := parseInstanceURL(raw)
	if a.transient == nil {
		a.transient = make(map[string]string)
	}
	a.transient[raw] = address
	return address
}

func (a *batchAddresses) spill(item *registry.ServiceInstance, prev []overflowRow) Instance {
	if item == nil {
		return Instance{}
	}
	if n := len(prev); n > 0 && prev[n-1].row.endpoint == item.Endpoint {
		return project(item, prev[n-1].row.Address, overflow)
	}
	return project(item, a.resolve(item.Endpoint, overflow), overflow)
}

func project(s *registry.ServiceInstance, address string, mode projection) Instance {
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
func (r Instance) refresh(item *registry.ServiceInstance, addresses *batchAddresses) Instance {
	if item == nil {
		return Instance{}
	}
	if r.ID != item.ID || r.endpoint != item.Endpoint || !slices.Equal(r.Services, item.Services) {
		return project(item, addresses.resolve(item.Endpoint, retained), retained)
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
		suffix  []Instance
		limit   budget
		moved   map[identity]Instance
		old     = s.rows
		n       = min(len(list), maxInstances)
		changes = Changes{Full: old == nil || s.overflow || (len(old) == 0) != (n == 0)}
		resize  = len(old) != n
		reindex bool
		next    = old
	)
	if n == 0 {
		// A non-nil empty slice distinguishes repeated empties from the first update.
		s.rows = []Instance{}
		s.overflow = false
		clear(s.endpoints)
		return s.rows, changes
	}
	if resize || old == nil {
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
		s.endpoints = make(endpointIndex, n)
	}
	addresses := batchAddresses{retained: s.endpoints}
	for i, item := range list {
		if i >= n || !limit.admit(item) {
			if changes.overflow == nil {
				changes.Full = true
				changes.overflow = make([]overflowRow, 0, max(1, len(list)-n))
			}
			if i < n {
				if i < len(old) && old[i].endpoint != "" {
					reindex = true
				}
				next[i] = Instance{}
			}
			row := addresses.spill(item, changes.overflow)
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
					reindex = true
				}
			}
			if moved != nil {
				previous = moved[identity{item.ID, item.Endpoint}]
			}
		}
		after := previous.refresh(item, &addresses)
		if !changes.Full {
			changes.mark(before, after)
		}
		if !reindex && before.endpoint != after.endpoint {
			s.endpoints.remove(before.endpoint)
			s.endpoints.add(&after)
		}
		next[i] = after
	}
	for _, removed := range old[min(len(list), len(old)):] {
		if !changes.Full {
			changes.mark(removed, Instance{})
		}
		if !reindex {
			s.endpoints.remove(removed.endpoint)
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
		for i := range next {
			s.endpoints.add(&next[i])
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
