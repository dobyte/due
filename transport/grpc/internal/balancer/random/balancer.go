package random

import (
	"math/rand"
	"sync"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"github.com/dobyte/due/v2/errors"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
)

var _ balancer.Balancer = &Balancer{}

// Balancer is a random load balancer.
//
// It picks a ready sub-connection at random to handle a request.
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

	b.reconciler.Sync(s.ResolverState, b.cc, b.subConns, b.scStates, &b.cse)
	b.publishPicker()

	return nil
}

// Only an unchanged Ready picker may suppress publication. In particular a
// resolver error must not mask recovery to Connecting or an empty update.
func (b *Balancer) publishPicker() {
	previous := b.picker
	b.updatePicker()
	if previous == b.picker && b.cse.CurrentState() == connectivity.Ready {
		return
	}
	b.cc.UpdateState(balancer.State{ConnectivityState: b.cse.CurrentState(), Picker: b.picker})
}

func (b *Balancer) updatePicker() {
	// An ordinary picker error lets fail-fast RPCs return Unavailable
	// while WaitForReady calls keep waiting for a recovery.
	if b.cse.CurrentState() == connectivity.TransientFailure {
		b.picker = &Picker{err: errors.ErrNotFoundEndpoint}
		return
	}

	if p, ok := b.picker.(*Picker); ok && p.err == nil && b.sameReadySet(p) {
		return
	}

	readyConns := make([]balancer.SubConn, 0, len(b.subConns))
	for sc, state := range b.scStates {
		if state == connectivity.Ready {
			readyConns = append(readyConns, sc)
		}
	}

	if len(readyConns) == 0 {
		b.picker = &Picker{err: balancer.ErrNoSubConnAvailable}
		return
	}

	b.picker = &Picker{subConns: readyConns}
}

func (b *Balancer) sameReadySet(p *Picker) bool {
	if backend.ReadyCount(b.scStates) != len(p.subConns) {
		return false
	}
	for _, sc := range p.subConns {
		if b.scStates[sc] != connectivity.Ready {
			return false
		}
	}
	return true
}

// ResolverError handles a resolver error.
//
// A ready connection remains usable while the resolver retries.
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

	if backend.Transition(sc, state.ConnectivityState, b.subConns, b.scStates, &b.cse) {
		b.publishPicker()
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

// Picker is the random picker that selects one sub-connection from the list at random.
type Picker struct {
	subConns []balancer.SubConn
	err      error
}

var _ balancer.Picker = &Picker{}

// Pick selects a target sub-connection.
//
// It returns the only sub-connection directly when there is one, and picks at random otherwise.
func (p *Picker) Pick(info balancer.PickInfo) (balancer.PickResult, error) {
	if p.err != nil {
		return balancer.PickResult{}, p.err
	}

	if len(p.subConns) == 0 {
		return balancer.PickResult{}, balancer.ErrNoSubConnAvailable
	}

	if len(p.subConns) == 1 {
		return balancer.PickResult{SubConn: p.subConns[0]}, nil
	}

	idx := rand.Intn(len(p.subConns))

	return balancer.PickResult{SubConn: p.subConns[idx]}, nil
}
