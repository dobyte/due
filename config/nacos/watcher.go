package nacos

import (
	"context"
	"maps"
	"sync"

	"github.com/dobyte/due/v2/config"
	"github.com/nacos-group/nacos-sdk-go/v2/util"
)

// watchProgress records delivered changes across reopens. The worker's known
// map can be ahead of Next when a change is pending at shutdown.
type watchProgress struct {
	mu      sync.Mutex
	digests map[string]string
}

func snapshotDigests(configs []*config.Configuration, entries map[string]cachedItem) map[string]string {
	digests := make(map[string]string, len(configs))
	for _, cfg := range configs {
		if entry, ok := entries[cfg.FullPath]; ok {
			digests[cfg.FullPath] = entry.md5
		} else {
			digests[cfg.FullPath] = util.Md5(string(cfg.Content))
		}
	}
	return digests
}

type pendingChange struct {
	cfg    *config.Configuration
	digest string
}

// watcher watches configuration changes.
type watcher struct {
	generation uint64
	ctx        context.Context          // Context
	cancel     context.CancelFunc       // Cancel function
	source     *Source                  // Config source
	chWatch    chan struct{}            // Config change notification signal
	mu         sync.Mutex               // Mutex guarding the pending configurations
	known      map[string]string        // Digests, owned by the source refresh worker
	progress   *watchProgress           // Optional configurator progress across reopens
	pending    map[string]pendingChange // Latest change per full path
}

// newWatcher creates a watcher.
func newWatcher(ctx context.Context, s *Source) *watcher {
	w := &watcher{}
	w.ctx, w.cancel = context.WithCancel(ctx)
	w.source = s
	w.chWatch = make(chan struct{}, 1)
	w.pending = make(map[string]pendingChange)
	if progress, ok := ctx.Value(watchProgressKey{s}).(*watchProgress); ok {
		w.progress = progress
		progress.mu.Lock()
		w.known = maps.Clone(progress.digests)
		progress.mu.Unlock()
	} else {
		s.cacheMu.Lock()
		w.known = maps.Clone(s.baseline)
		s.cacheMu.Unlock()
	}
	if w.known == nil {
		w.known = make(map[string]string)
	}
	return w
}

// notice notifies a configuration change. It merges pending configurations by
// their full path so that the latest configuration of every dataId is delivered,
// even when two dataIds share a base name, and sends the signal without blocking
// so that the notification flow is not stalled.
func (w *watcher) notice(configuration *config.Configuration, digest string) {
	w.mu.Lock()
	w.pending[configuration.FullPath] = pendingChange{cfg: configuration, digest: digest}
	w.mu.Unlock()

	// Send the signal without blocking so that a slow or stopped watcher does not stall notification.
	select {
	case w.chWatch <- struct{}{}:
	default:
	}
}

// Next returns the changed configuration list.
//
// It blocks until at least one configuration change is pending and returns every
// latest pending configuration; it returns an error when the context is cancelled.
func (w *watcher) Next() ([]*config.Configuration, error) {
	for {
		select {
		case <-w.ctx.Done():
			return nil, w.ctx.Err()
		case <-w.chWatch:
		}

		if configs := w.takePending(); len(configs) > 0 {
			return configs, nil
		}

		// The signal carried no configuration: its changes were merged into a previous Next call.
		// Keep waiting instead of returning an empty result.
	}
}

// takePending drains and returns the pending configurations, keyed by full path.
func (w *watcher) takePending() []*config.Configuration {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.pending) == 0 {
		return nil
	}

	configs := make([]*config.Configuration, 0, len(w.pending))
	if w.progress != nil {
		w.progress.mu.Lock()
		defer w.progress.mu.Unlock()
	}
	for file, change := range w.pending {
		configs = append(configs, change.cfg)
		if w.progress == nil {
			continue
		}
		if change.cfg.Deleted {
			delete(w.progress.digests, file)
		} else {
			w.progress.digests[file] = change.digest
		}
	}
	clear(w.pending)

	return configs
}

// Stop stops watching.
//
// Watching is managed by [Source], so stopping a single watcher does not need to
// cancel config listening; the [Source]'s refresh worker is
// responsible for registering and cancelling listening.
func (w *watcher) Stop() error {
	w.cancel()
	w.source.watchers.Delete(w)

	return nil
}
