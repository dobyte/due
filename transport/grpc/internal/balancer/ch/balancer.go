package ch

import (
	"cmp"
	"context"
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"sync"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"google.golang.org/grpc/balancer"
	"google.golang.org/grpc/connectivity"
)

const (
	virtualNodes = 150 // Virtual nodes per SubConn.
	// Bound the extra ring to 38,400 points per balancer.
	maxCachedMembers = 256
)

var _ balancer.Balancer = &Balancer{}

// Balancer is a consistent hash load balancer.
//
// It maintains a hash ring so that requests with the same key are always routed to the same
// sub-connection.
type Balancer struct {
	cc         balancer.ClientConn
	opts       balancer.BuildOptions
	subConns   map[balancer.SubConn]backend.Route
	scStates   map[balancer.SubConn]connectivity.State
	reconciler backend.Reconciler
	cse        balancer.ConnectivityStateEvaluator
	picker     balancer.Picker
	prior      *Picker // One immutable ring for a transient change to readiness.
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
	if !changes.ReadyRemoved && b.cse.CurrentState() == connectivity.Ready {
		b.prior = nil // Resolver refreshes always invalidate the previous ring.
		return nil
	}
	b.publishPicker(false)

	return nil
}

// Only an unchanged Ready picker may suppress publication. In particular a
// resolver error must not mask recovery to Connecting or an empty update.
func (b *Balancer) publishPicker(allowReuse bool) {
	state := b.cse.CurrentState()
	if !allowReuse || state != connectivity.Ready {
		b.prior = nil
	}
	if p := backend.UnreadyPicker(state); p != nil {
		b.picker = p
	} else {
		previous := b.picker
		b.updateReadyPicker(allowReuse)
		if previous == b.picker {
			return
		}
	}
	b.cc.UpdateState(balancer.State{ConnectivityState: state, Picker: b.picker})
}

func (b *Balancer) updateReadyPicker(allowReuse bool) {
	var (
		previous, _ = b.picker.(*Picker)
		count       = backend.ReadyCount(b.scStates)
	)
	if previous != nil && b.sameReadySet(previous, count) {
		return
	}

	// Avoid retaining the penultimate ring during normal startup. Arm the
	// cache on a departure and swap only on an exact match, including keys.
	if allowReuse && len(b.subConns) <= maxCachedMembers && previous != nil {
		if b.prior != nil && b.sameReadySet(b.prior, count) {
			b.picker, b.prior = b.prior, previous
			return
		}
		b.prior = nil
		if len(previous.members) > count {
			b.prior = previous
		}
	}
	b.picker = b.buildPicker(previous, count)
}

func (b *Balancer) buildPicker(previous *Picker, count int) *Picker {
	var (
		ready = make([]*hashSubConn, 0, count)
		next  = &Picker{members: make(map[balancer.SubConn]*hashSubConn, count)}
	)
	for sc, route := range b.subConns {
		if b.scStates[sc] != connectivity.Ready {
			continue
		}
		var member *hashSubConn
		if previous != nil {
			member = previous.members[sc]
		}
		if member == nil || member.key != route.Key || (count > 1 && member.hashes == nil) {
			member = &hashSubConn{sc: sc, key: route.Key}
			if count > 1 {
				member.hashes = virtualHashes(route.Key)
			}
		}
		next.members[sc] = member
		ready = append(ready, member)
	}
	if count == 1 {
		next.single = ready[0].sc
	} else {
		if previous == nil || previous.ring == nil {
			next.ring = newConsistentRing(ready)
		} else {
			next.ring = next.mergeRing(previous, ready)
		}
	}
	return next
}

func (b *Balancer) sameReadySet(p *Picker, count int) bool {
	if len(p.members) != count {
		return false
	}
	for sc, member := range p.members {
		if b.scStates[sc] != connectivity.Ready || b.subConns[sc].Key != member.key {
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

func (b *Balancer) UpdateSubConnState(sc balancer.SubConn, state balancer.SubConnState) {
	b.mu.Lock()
	defer b.mu.Unlock()

	shutdown := state.ConnectivityState == connectivity.Shutdown
	if shutdown {
		// Even a non-ready member may belong to the cached picker.
		b.prior = nil
	}
	if publish, _ := backend.Transition(sc, state.ConnectivityState, b.subConns, b.scStates, &b.cse); publish {
		b.publishPicker(!shutdown)
	}
}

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
	b.prior = nil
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

// hashSubConn is a sub-connection to be hashed.
type hashSubConn struct {
	sc     balancer.SubConn
	key    string // Hash node identifier (service address)
	hashes *[virtualNodes]uint32
}

// ringNode is a node on the hash ring.
type ringNode struct {
	hash   uint32
	index  uint32
	member *hashSubConn
}

// consistentRing is a consistent hash ring sorted by hash value in ascending order.
type consistentRing struct {
	nodes []ringNode
}

// hashKey computes the hash of a string; FNV-1a offers better distribution.
func hashKey(key string) uint32 {
	return hashBytes([]byte(key))
}

func hashBytes(key []byte) uint32 {
	h := fnv.New32a()
	_, _ = h.Write(key)
	return h.Sum32()
}

// Preserve the original FNV-1a hash of "address#index". The immutable
// table is shared by consecutive pickers while the same member remains ready.
func virtualHashes(key string) *[virtualNodes]uint32 {
	var (
		hashes = new([virtualNodes]uint32)
		buf    = make([]byte, 0, len(key)+4)
		prefix = append(append(buf, key...), '#')
	)
	for i := range hashes {
		hashes[i] = hashBytes(strconv.AppendInt(prefix, int64(i), 10))
	}
	return hashes
}

// newConsistentRing builds a hash ring, generating several virtual nodes per sub-connection to
// balance distribution.
func newConsistentRing(subConns []*hashSubConn) *consistentRing {
	return &consistentRing{nodes: sortedPoints(subConns, len(subConns))}
}

// Keep the original collision order independent of map iteration.
func comparePoint(a, b ringNode) int {
	if a.hash != b.hash {
		return cmp.Compare(a.hash, b.hash)
	}
	if a.member.key != b.member.key {
		return cmp.Compare(a.member.key, b.member.key)
	}
	return cmp.Compare(a.index, b.index)
}

func sortedPoints(members []*hashSubConn, capacity int) []ringNode {
	nodes := make([]ringNode, 0, capacity*virtualNodes)
	for _, sc := range members {
		hashes := sc.hashes
		if hashes == nil {
			hashes = virtualHashes(sc.key)
		}
		for index, hash := range hashes {
			nodes = append(nodes, ringNode{hash: hash, index: uint32(index), member: sc})
		}
	}
	slices.SortFunc(nodes, comparePoint)
	return nodes
}

// Only sort new members. Merge backwards into the spare capacity of the
// sorted delta so concurrent calls can keep using the previous ring.
func (p *Picker) mergeRing(old *Picker, ready []*hashSubConn) *consistentRing {
	// With a steep shrink, scanning every old point costs more than
	// sorting the small surviving set, whose hashes are already cached.
	if len(old.members) > 8*len(p.members) {
		return newConsistentRing(ready)
	}
	added := ready[:0]
	for _, m := range ready {
		if old.members[m.sc] != m {
			added = append(added, m)
		}
	}
	var (
		retired    *hashSubConn
		departures map[*hashSubConn]struct{}
		delta      = sortedPoints(added, len(p.members))
		nodes      = delta[:cap(delta)]
		out        = len(nodes)
		removed    = len(old.members) + len(added) - len(p.members)
	)
	// Resolve the SubConn interface once per member. A replacement on
	// the same SubConn retires the old member, including its ring points.
	if removed > 1 {
		departures = make(map[*hashSubConn]struct{}, removed)
	}
	if removed > 0 {
		for sc, m := range old.members {
			if p.members[sc] == m {
				continue
			}
			if removed == 1 {
				retired = m
				break
			}
			departures[m] = struct{}{}
		}
	}
	for _, node := range slices.Backward(old.ring.nodes) {
		if node.member == retired {
			continue
		}
		if departures != nil {
			if _, ok := departures[node.member]; ok {
				continue
			}
		}
		for len(delta) > 0 && comparePoint(delta[len(delta)-1], node) > 0 {
			out--
			nodes[out] = delta[len(delta)-1]
			delta = delta[:len(delta)-1]
		}
		out--
		nodes[out] = node
	}
	// Any remaining delta already occupies the start of nodes.
	return &consistentRing{nodes: nodes}
}

// get returns the sub-connection for the given hash key.
func (r *consistentRing) get(key string) (balancer.SubConn, bool) {
	if len(r.nodes) == 0 {
		return nil, false
	}

	var (
		hash = hashKey(key)
		idx  = sort.Search(len(r.nodes), func(i int) bool { return r.nodes[i].hash >= hash })
	)
	if idx == len(r.nodes) {
		idx = 0
	}

	return r.nodes[idx].member.sc, true
}

// hashKeyCtxKey is the context key for the consistent hash key.
type hashKeyCtxKey struct{}

// WithHashKey injects the consistent hash key into the context; when unset, the RPC method name is
// used as the hash key by default.
func WithHashKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, hashKeyCtxKey{}, key)
}

func getHashKey(ctx context.Context) string {
	if ctx == nil {
		return ""
	}

	if key, ok := ctx.Value(hashKeyCtxKey{}).(string); ok {
		return key
	}

	return ""
}

// Picker is the consistent hash picker that selects a target sub-connection based on the hash ring.
type Picker struct {
	ring    *consistentRing
	single  balancer.SubConn
	members map[balancer.SubConn]*hashSubConn
	err     error
}

var _ balancer.Picker = &Picker{}

// Pick selects a target sub-connection.
//
// It routes by the hash key in the request context and falls back to the RPC method name when none
// is specified.
func (p *Picker) Pick(info balancer.PickInfo) (balancer.PickResult, error) {
	if p.err != nil {
		return balancer.PickResult{}, p.err
	}

	if p.single != nil {
		return balancer.PickResult{SubConn: p.single}, nil
	}
	key := getHashKey(info.Ctx)
	if key == "" {
		key = info.FullMethodName
	}

	if sc, ok := p.ring.get(key); ok {
		return balancer.PickResult{SubConn: sc}, nil
	}

	return balancer.PickResult{}, balancer.ErrNoSubConnAvailable
}
