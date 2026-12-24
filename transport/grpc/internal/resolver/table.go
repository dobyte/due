package resolver

import (
	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"github.com/dobyte/due/v2/cluster"
	"google.golang.org/grpc/attributes"
	"google.golang.org/grpc/resolver"
)

// Table owns one entry per live target. Only the immutable state escapes
// the builder lock. The other fields are scratch for ordered comparisons.
type Table map[string]*target

// Updates carries only the winning tier and immutable state. A nil state
// represents a removed target. Subscriptions need only the keys.
type Updates map[string]route

type route struct {
	state    *resolver.State
	priority int
}

type target struct {
	route
	count   int
	changed bool
}

func (t Table) State(name string) *resolver.State {
	if entry := t[name]; entry != nil {
		return entry.state
	}
	return nil
}

// Reconcile compares only candidate targets, or all live targets when
// history is incomplete. Caller holds the write lock, including both passes.
func (t Table) Reconcile(rows []Instance, changes Changes, byService bool) Updates {
	keys := changes.IDs
	if byService {
		keys = changes.Services
	}
	if !changes.Full && len(keys) == 0 {
		return nil
	}
	// Count and compare the winning tier in registry order. A better tier
	// supersedes all earlier candidates, including any mismatches.
	for row := range changes.instances(rows) {
		if row.Address == "" {
			continue
		}
		if !byService {
			if _, ok := keys[row.ID]; changes.Full || ok {
				t.compare(row.ID, 1, row.Address, nil)
			}
			continue
		}
		priority := tier(row.State)
		if priority == 0 {
			continue
		}
		for _, name := range row.Services {
			if _, ok := keys[name]; changes.Full || ok {
				t.compare(name, priority, row.Address, row)
			}
		}
	}

	var changed Updates
	finish := func(name string, entry *target) {
		if entry == nil {
			return
		}
		count := entry.count
		entry.count = 0
		if count == 0 {
			delete(t, name)
			entry.route = route{}
		} else {
			if !entry.changed && len(entry.state.Addresses) == count {
				return
			}
			entry.state = &resolver.State{Addresses: make([]resolver.Address, 0, count)}
		}
		if changed == nil {
			changed = make(Updates)
		}
		changed[name] = entry.route
	}
	if changes.Full {
		for name, entry := range t {
			finish(name, entry)
		}
	} else {
		for name := range keys {
			finish(name, t[name])
		}
	}
	if len(changed) == 0 {
		return nil
	}
	for row := range changes.instances(rows) {
		if row.Address == "" {
			continue
		}
		if !byService {
			if state := changed[row.ID].state; state != nil {
				state.Addresses = append(state.Addresses, resolver.Address{Addr: row.Address})
			}
			continue
		}
		priority := tier(row.State)
		if priority == 0 {
			continue
		}
		weight := row.Weight
		for _, name := range row.Services {
			if entry := changed[name]; entry.priority == priority {
				if weight == nil {
					weight = weightAttributes(row.weight)
				}
				entry.state.Addresses = append(entry.state.Addresses, resolver.Address{Addr: row.Address, BalancerAttributes: weight})
			}
		}
	}
	return changed
}

func (r *Instance) matchesWeight(prev *attributes.Attributes) bool {
	if r.Weight != nil {
		return r.Weight == prev || r.Weight.Equal(prev)
	}
	return prev.Value(backend.WeightAttrKey) == r.weight
}

// Direct targets pass nil for the service and ignore weights.
func (t Table) compare(name string, priority int, addr string, service *Instance) {
	entry := t[name]
	if entry == nil {
		entry = &target{}
		t[name] = entry
	}
	if entry.count == 0 || priority > entry.priority {
		entry.priority = priority
		entry.count = 0
		entry.changed = entry.state == nil
	} else if priority < entry.priority {
		return
	}
	if !entry.changed {
		old := entry.state.Addresses
		entry.changed = entry.count >= len(old)
		if !entry.changed {
			prev := &old[entry.count]
			entry.changed = prev.Addr != addr || (service != nil && !service.matchesWeight(prev.BalancerAttributes))
		}
	}
	entry.count++
}

func tier(state string) int {
	switch state {
	case cluster.Work.String():
		return 3
	case cluster.Busy.String():
		return 2
	case cluster.Hang.String():
		return 1
	}
	return 0
}
