package client

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	"github.com/dobyte/due/v2/utils/xreflect"
)

// Optional paired extensions. Revisions must be comparable and monotonically
// increasing for the same service within one subscription.
type revisionDiscovery interface {
	ServicesWithRevision(context.Context, string) ([]*registry.ServiceInstance, uint64, error)
}

type revisionWatcher interface {
	NextWithRevision() ([]*registry.ServiceInstance, uint64, error)
}

type watchSnapshot struct {
	instances []*registry.ServiceInstance
	versioned revisionWatcher
	revision  uint64
	synced    bool
}

// Keep the acquired watcher in the return values even when the initial
// query panics. Its owner must publish the failure before invoking Stop.
func (b *Builder) subscribe(d registry.Discovery) (w registry.Watcher, snapshot *watchSnapshot, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("grpc discovery subscription panic: %v", v)
		}
	}()
	// A changes-only watcher cannot cover a gap between listing and subscribing.
	w, err = b.openWatcher(d)
	if xreflect.IsNil(w) {
		if err == nil {
			err = errors.ErrWatcherStopped
		}
		return nil, nil, err
	}
	// A partially established subscription still needs a matching Stop.
	if err != nil {
		return w, nil, err
	}
	if err = b.ctx.Err(); err != nil {
		return w, nil, err
	}

	snapshot = &watchSnapshot{}
	reader, ok := d.(revisionDiscovery)
	if watch, hasRevision := w.(revisionWatcher); ok && hasRevision {
		ctx, cancel := context.WithTimeout(b.ctx, defaultTimeout)
		defer cancel()
		snapshot.versioned = watch
		snapshot.instances, snapshot.revision, err = reader.ServicesWithRevision(ctx, cluster.Mesh.String())
	} else {
		snapshot.instances, err = b.list(d)
	}
	return w, snapshot, err
}

func (b *Builder) openWatcher(d registry.Discovery) (registry.Watcher, error) {
	ctx, cancel := context.WithTimeout(b.ctx, defaultTimeout)
	defer cancel()
	return d.Watch(ctx, cluster.Mesh.String())
}

// StopWatcher isolates user callbacks during both failed setup and shutdown.
func StopWatcher(w registry.Watcher) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("grpc watcher stop panic: %v", v)
		}
	}()
	return w.Stop()
}

func (s *watchSnapshot) next(b *Builder, d registry.Discovery, w registry.Watcher) (instances []*registry.ServiceInstance, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%w: grpc watcher panic: %v", errors.ErrWatcherStopped, v)
		}
	}()
	if s.versioned != nil {
		s.instances = nil
		for b.ctx.Err() == nil {
			event, revision, err := s.versioned.NextWithRevision()
			if err != nil {
				return nil, err
			}
			if revision > s.revision {
				s.revision = revision
				return event, nil
			}
		}
		return nil, b.ctx.Err()
	}
	event, err := w.Next()
	if err != nil || s.synced || b.ctx.Err() != nil {
		return event, err
	}
	// A queued initial event can predate the list. Don't drop the first
	// event unconditionally: a changes-only watch may already be newer.
	if sameInstances(s.instances, event) {
		s.synced = true
		s.instances = nil
		return event, nil
	}
	// Allow a transient list failure, then replace the subscription. Waiting
	// indefinitely here would also prevent observing a stopped watcher.
	for attempt := range 2 {
		if b.ctx.Err() != nil {
			return nil, b.ctx.Err()
		}
		latest, err := b.list(d)
		if err == nil {
			s.synced = sameInstances(event, latest)
			if s.synced {
				s.instances = nil
			} else {
				s.instances = latest
			}
			return latest, nil
		}
		if attempt == 0 && !b.wait(time.Second) {
			return nil, b.ctx.Err()
		}
	}
	return nil, errors.ErrWatcherStopped
}

// Compare complete registry snapshots, including non-routing fields. A nil
// collection and an empty one must remain distinct during initial synchronization.
func sameInstances(a, b []*registry.ServiceInstance) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i, x := range a {
		y := b[i]
		if x == y {
			continue
		}
		if x == nil || y == nil || x.ID != y.ID || x.Name != y.Name || x.Kind != y.Kind || x.Alias != y.Alias ||
			x.State != y.State || x.Endpoint != y.Endpoint || x.Weight != y.Weight {
			return false
		}
		if !sameSlice(x.Events, y.Events) || !sameSlice(x.Routes, y.Routes) || !sameSlice(x.Services, y.Services) ||
			(x.Metadata == nil) != (y.Metadata == nil) || !maps.Equal(x.Metadata, y.Metadata) {
			return false
		}
	}
	return true
}

func sameSlice[T comparable](a, b []T) bool {
	return (a == nil) == (b == nil) && slices.Equal(a, b)
}

func (b *Builder) list(d registry.Discovery) ([]*registry.ServiceInstance, error) {
	ctx, cancel := context.WithTimeout(b.ctx, defaultTimeout)
	defer cancel()
	return d.Services(ctx, cluster.Mesh.String())
}
