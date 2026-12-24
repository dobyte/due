package wrr

import (
	"sync"
	"sync/atomic"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/resolver"
)

// WeightAttrKey is the attribute key for the service instance weight, attached to the address by
// the resolver.
const WeightAttrKey = backend.WeightAttrKey

var _ balancer.Balancer = &Balancer{}

// Balancer is a weighted round-robin load balancer.
//
// It distributes requests among ready sub-connections by weight using the smooth weighted
// round-robin algorithm.
type Balancer struct {
	cc         balancer.ClientConn
	opts       balancer.BuildOptions
	subConns   map[balancer.SubConn]backend.Route
	scStates   map[balancer.SubConn]connectivity.State
	reconciler backend.Reconciler
	cse        balancer.ConnectivityStateEvaluator
	picker     balancer.Picker
	mu         sync.Mutex
}

// UpdateClientConnState updates the client connection state.
//
// It synchronizes the address list pushed by the resolver, removes stale sub-connections and
// creates missing ones.
func (b *Balancer) UpdateClientConnState(s balancer.ClientConnState) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	changes := b.reconciler.Sync(s.ResolverState, b.cc, b.subConns, b.scStates, &b.cse)
	if !changes.ReadyUpdated && !changes.ReadyRemoved && b.cse.CurrentState() == connectivity.Ready {
		return nil
	}
	b.publishPicker(0)

	return nil
}

// Only an unchanged Ready picker may suppress publication. In particular a
// resolver error must not mask recovery to Connecting or an empty update.
func (b *Balancer) publishPicker(delta int) {
	state := b.cse.CurrentState()
	if p := backend.UnreadyPicker(state); p != nil {
		b.picker = p
	} else {
		previous := b.picker
		b.updateReadyPicker(delta)
		if previous == b.picker {
			return
		}
	}
	b.cc.UpdateState(balancer.State{ConnectivityState: state, Picker: b.picker})
}

func (b *Balancer) updateReadyPicker(delta int) {
	// The picker owns the dynamic weights. Retain it across identical
	// snapshots and changes affecting only non-ready connections.
	// A resolver refresh may remove multiple members. A SubConn notification
	// changes the previous ready count by exactly one while still ready.
	var (
		p, _  = b.picker.(*Picker)
		count = delta
	)
	if delta == 0 {
		count = backend.ReadyCount(b.scStates)
		if p != nil && len(p.subConns) == count && b.sameReadySet(p) {
			return
		}
	} else if p != nil {
		count += len(p.subConns)
	}
	readyConns := make([]weightedSubConn, 0, count)
	for sc, addr := range b.subConns {
		if b.scStates[sc] == connectivity.Ready {
			readyConns = append(readyConns, weightedSubConn{
				sc:     sc,
				weight: uint32(endpointWeight(addr.Endpoint)),
			})
		}
	}

	b.picker = newPicker(readyConns)
}

func (b *Balancer) sameReadySet(p *Picker) bool {
	// sc and weight are immutable. Only Pick touches currentWeight.
	for i := range p.subConns {
		entry := &p.subConns[i]
		if b.scStates[entry.sc] != connectivity.Ready || endpointWeight(b.subConns[entry.sc].Endpoint) != int(entry.weight) {
			return false
		}
	}
	return true
}

func (b *Balancer) ResolverError(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// A failed lookup does not withdraw the last usable snapshot. An
	// explicit empty update still removes all SubConns through Sync.
	if b.cse.CurrentState() == connectivity.Ready {
		return
	}
	b.picker = &Picker{err: err}
	b.cc.UpdateState(balancer.State{
		ConnectivityState: connectivity.TransientFailure,
		Picker:            b.picker,
	})
}

// UpdateSubConnState updates the sub-connection state.
//
// An idle connection triggers a reconnect, a shutdown connection is removed from the map, and the
// picker is updated accordingly.
func (b *Balancer) UpdateSubConnState(sc balancer.SubConn, state balancer.SubConnState) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if publish, delta := backend.Transition(sc, state.ConnectivityState, b.subConns, b.scStates, &b.cse); publish {
		b.publishPicker(delta)
	}
}

// Close closes the load balancer, shuts down all sub-connections and clears its state.
func (b *Balancer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()

	for sc := range b.subConns {
		sc.Shutdown()
	}

	b.subConns = nil
	b.scStates = nil
	b.reconciler = backend.Reconciler{}
	b.picker = nil
}

// ExitIdle leaves the idle state and triggers a connection for every idle sub-connection.
func (b *Balancer) ExitIdle() {
	b.mu.Lock()
	defer b.mu.Unlock()

	for sc, state := range b.scStates {
		if state == connectivity.Idle {
			backend.Connect(sc, b.subConns)
		}
	}
}

// Endpoint attributes take precedence. Legacy resolvers may attach a weight
// to just one address. Resolve conflicts independently of the dial order.
func endpointWeight(ep resolver.Endpoint) int {
	if w, ok := ep.Attributes.Value(WeightAttrKey).(uint32); ok {
		return max(1, int(w))
	}
	weight := 1
	for _, addr := range ep.Addresses {
		weight = max(weight, getWeight(addr))
	}
	return weight
}

// getWeight reads the service instance weight from the address attributes, defaulting to 1 when it
// is unset or missing.
func getWeight(addr resolver.Address) int {
	if addr.BalancerAttributes != nil {
		if v, ok := addr.BalancerAttributes.Value(WeightAttrKey).(uint32); ok && v > 0 {
			return int(v)
		}
	}
	if addr.Attributes != nil {
		if v, ok := addr.Attributes.Value(WeightAttrKey).(uint32); ok && v > 0 {
			return int(v)
		}
	}
	return 1
}

// weightedSubConn is a weighted sub-connection that keeps the weight state required by the smooth
// weighted round-robin algorithm.
type weightedSubConn struct {
	sc            balancer.SubConn
	currentWeight int64  // Smooth weighted round-robin dynamic weight
	weight        uint32 // Static weight
	slot          uint16 // Only populated for a bounded rotation.
}

// Picker is the weighted round-robin picker.
type Picker struct {
	subConns []weightedSubConn
	err      error
	equal    bool
	total    int64
	mu       sync.Mutex
	// The first smooth cycle fills the bounded table under mu. After
	// publication the table is immutable, including its slice header.
	cycle8    []uint8
	cycle16   []uint16
	published atomic.Bool

	// Keep the contended counter off the 64-byte cache lines containing
	// the read-only rotation table and picker metadata.
	padding [64]byte
	next    atomic.Uint64
}

// Only one table is allocated. A byte can address slots 0 through 255.
const maxCycleBytes = 8 << 10

func newPicker(entries []weightedSubConn) *Picker {
	var (
		divisor int64
		p       = &Picker{subConns: entries, equal: true}
	)
	for _, entry := range entries {
		weight := int64(entry.weight)
		p.total += weight
		for divisor != 1 && weight != 0 {
			divisor, weight = weight, divisor%weight
		}
		if entry.weight != entries[0].weight {
			p.equal = false
		}
	}
	if p.equal || divisor == 0 {
		return p
	}
	period := p.total / divisor
	switch {
	case len(entries) <= 256 && period <= maxCycleBytes:
		p.cycle8 = make([]uint8, 0, period)
	case period <= maxCycleBytes/2:
		p.cycle16 = make([]uint16, 0, period)
	default:
		return p
	}
	for i := range entries {
		entries[i].slot = uint16(i)
	}
	return p
}

var _ balancer.Picker = &Picker{}

// Pick selects a target sub-connection.
//
// Equal weights and completed smooth cycles rotate without taking the lock.
func (p *Picker) Pick(_ balancer.PickInfo) (balancer.PickResult, error) {
	if p.err != nil {
		return balancer.PickResult{}, p.err
	}

	if len(p.subConns) == 0 {
		return balancer.PickResult{}, balancer.ErrNoSubConnAvailable
	}

	if len(p.subConns) == 1 {
		return balancer.PickResult{SubConn: p.subConns[0].sc}, nil
	}
	if p.equal {
		idx := (p.next.Add(1) - 1) % uint64(len(p.subConns))
		return balancer.PickResult{SubConn: p.subConns[idx].sc}, nil
	}

	if p.published.Load() {
		return p.rotate(), nil
	}
	p.mu.Lock()
	if p.published.Load() {
		p.mu.Unlock()
		return p.rotate(), nil
	}
	var best *weightedSubConn
	for i := range p.subConns {
		sc := &p.subConns[i]
		sc.currentWeight += int64(sc.weight)
		if best == nil || sc.currentWeight > best.currentWeight {
			best = sc
		}
	}
	best.currentWeight -= p.total
	if p.cycle8 != nil || p.cycle16 != nil {
		p.record(best.slot)
	}
	p.mu.Unlock()
	return balancer.PickResult{SubConn: best.sc}, nil
}

// Caller holds mu. Only repeat an exact return to the initial state.
func (p *Picker) record(slot uint16) {
	if p.cycle8 != nil {
		p.cycle8 = append(p.cycle8, uint8(slot))
		if len(p.cycle8) < cap(p.cycle8) {
			return
		}
	} else {
		p.cycle16 = append(p.cycle16, slot)
		if len(p.cycle16) < cap(p.cycle16) {
			return
		}
	}
	for _, entry := range p.subConns {
		if entry.currentWeight != 0 {
			p.cycle8 = nil
			p.cycle16 = nil
			return
		}
	}
	p.published.Store(true)
}

func (p *Picker) rotate() balancer.PickResult {
	i := p.next.Add(1) - 1
	if p.cycle8 != nil {
		slot := p.cycle8[i%uint64(len(p.cycle8))]
		return balancer.PickResult{SubConn: p.subConns[slot].sc}
	}
	slot := p.cycle16[i%uint64(len(p.cycle16))]
	return balancer.PickResult{SubConn: p.subConns[slot].sc}
}
