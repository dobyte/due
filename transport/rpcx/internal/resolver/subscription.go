package resolver

import (
	"sync"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
)

// Directory owns immutable address snapshots indexed by service name or instance ID.
type Directory struct {
	mu       sync.Mutex
	pairs    map[string][]*cli.KVPair
	active   map[*subscription]struct{}
	revision uint64
	closed   bool
}

// Subscribe captures the initial snapshot and registers for later revisions
// under the same lock. Each pool can close its subscription independently.
func (d *Directory) Subscribe(name string) (cli.ServiceDiscovery, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, errors.ErrClientClosed
	}
	pairs, ok := d.pairs[name]
	if !ok {
		return nil, errors.ErrNotFoundServiceAddress
	}
	if d.active == nil {
		d.active = make(map[*subscription]struct{})
	}
	r := &subscription{
		owner:    d,
		name:     name,
		pairs:    pairs,
		revision: d.revision,
		watchers: make(map[chan []*cli.KVPair]struct{}),
	}
	d.active[r] = struct{}{}
	return r, nil
}

// Replace takes ownership of a newly built snapshot. Run subscriber filters
// outside the directory lock, since they can call back into discovery.
func (d *Directory) Replace(pairs map[string][]*cli.KVPair) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return
	}
	d.pairs = pairs
	d.revision++
	var (
		revision = d.revision
		active   = make([]*subscription, 0, len(d.active))
	)
	for r := range d.active {
		active = append(active, r)
	}
	d.mu.Unlock()
	for _, r := range active {
		r.update(revision, pairs[r.name])
	}
}

// Close stops all subscriptions and prevents new registrations.
func (d *Directory) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	for r := range d.active {
		r.stop()
	}
	d.active = nil
	d.pairs = nil
	return nil
}

type subscription struct {
	owner    *Directory
	name     string
	mu       sync.Mutex
	filter   cli.ServiceDiscoveryFilter
	pairs    []*cli.KVPair
	revision uint64
	watchers map[chan []*cli.KVPair]struct{} // nil after stop
}

var _ cli.ServiceDiscovery = (*subscription)(nil)

// RPCX sorts its input in place. Each read and each subscriber must own
// both the slice and the pairs it points to.
func clonePairs(pairs []*cli.KVPair) []*cli.KVPair {
	if len(pairs) == 0 {
		return nil
	}
	var (
		values = make([]cli.KVPair, len(pairs))
		result = make([]*cli.KVPair, len(pairs))
	)
	for i, p := range pairs {
		values[i] = *p
		result[i] = &values[i]
	}
	return result
}

func (r *subscription) GetServices() []*cli.KVPair {
	r.mu.Lock()
	pairs := r.pairs
	r.mu.Unlock()
	return clonePairs(pairs)
}

// RPCX calls GetServices before WatchService. Replay the current snapshot
// here, including an empty list when the last server has disappeared.
func (r *subscription) WatchService() chan []*cli.KVPair {
	ch := make(chan []*cli.KVPair, 1)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.watchers == nil {
		close(ch)
		return ch
	}
	r.watchers[ch] = struct{}{}
	ch <- clonePairs(r.pairs)
	return ch
}

func (r *subscription) RemoveWatcher(ch chan []*cli.KVPair) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.watchers[ch]; ok {
		delete(r.watchers, ch)
		close(ch)
	}
}

func (r *subscription) Clone(string) (cli.ServiceDiscovery, error) {
	return r, nil
}

func (r *subscription) SetFilter(filter cli.ServiceDiscoveryFilter) {
	r.mu.Lock()
	r.filter = filter
	r.mu.Unlock()
}

func (r *subscription) Close() {
	r.owner.mu.Lock()
	delete(r.owner.active, r)
	r.stop()
	r.owner.mu.Unlock()
}

func (r *subscription) stop() {
	r.mu.Lock()
	for ch := range r.watchers {
		close(ch)
	}
	r.watchers = nil
	r.mu.Unlock()
}

func (r *subscription) update(revision uint64, pairs []*cli.KVPair) {
	r.mu.Lock()
	if r.watchers == nil || revision <= r.revision {
		r.mu.Unlock()
		return
	}
	filter := r.filter
	r.mu.Unlock()
	if filter != nil {
		filtered := make([]*cli.KVPair, 0, len(pairs))
		for _, p := range pairs {
			candidate := *p
			if filter(&candidate) {
				filtered = append(filtered, p)
			}
		}
		pairs = filtered
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	// A newer revision may have finished while the filter was running.
	if r.watchers == nil || revision <= r.revision {
		return
	}
	r.revision = revision
	r.pairs = pairs
	for ch := range r.watchers {
		// Only this lock's holder sends or closes. Discard an unread
		// snapshot first so the single buffered slot always has room.
		select {
		case <-ch:
		default:
		}
		ch <- clonePairs(pairs)
	}
}
