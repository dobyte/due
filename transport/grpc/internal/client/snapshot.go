package client

import (
	"context"
	"reflect"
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

func (b *Builder) subscribe(d registry.Discovery) (registry.Watcher, *watchSnapshot, error) {
	// A changes-only watcher cannot cover a gap between listing and subscribing.
	ctx, cancel := context.WithTimeout(b.ctx, defaultTimeout)
	w, err := d.Watch(ctx, cluster.Mesh.String())
	cancel()
	if err != nil {
		return nil, nil, err
	}
	if xreflect.IsNil(w) {
		return nil, nil, errors.ErrWatcherStopped
	}
	if err = b.ctx.Err(); err != nil {
		return w, nil, err
	}

	ctx, cancel = context.WithTimeout(b.ctx, defaultTimeout)
	defer cancel()
	s := &watchSnapshot{}
	reader, ok := d.(revisionDiscovery)
	if watch, hasRevision := w.(revisionWatcher); ok && hasRevision {
		s.versioned = watch
		s.instances, s.revision, err = reader.ServicesWithRevision(ctx, cluster.Mesh.String())
	} else {
		s.instances, err = d.Services(ctx, cluster.Mesh.String())
	}
	return w, s, err
}

func (s *watchSnapshot) next(b *Builder, d registry.Discovery, w registry.Watcher) ([]*registry.ServiceInstance, error) {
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
	if reflect.DeepEqual(s.instances, event) {
		s.synced = true
		s.instances = nil
		return event, nil
	}
	for b.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(b.ctx, defaultTimeout)
		latest, err := d.Services(ctx, cluster.Mesh.String())
		cancel()
		if err == nil {
			s.synced = reflect.DeepEqual(event, latest)
			if s.synced {
				s.instances = nil
			} else {
				s.instances = latest
			}
			return latest, nil
		}
		if !b.wait(time.Second) {
			break
		}
	}
	return nil, b.ctx.Err()
}
