package nacos

import (
	"context"
	"maps"
	"sync"

	"github.com/dobyte/due/v2/config"
)

// watcher watches configuration changes.
type watcher struct {
	ctx     context.Context                  // Context
	cancel  context.CancelFunc               // Cancel function
	source  *Source                          // Config source
	chWatch chan struct{}                    // Config change notification signal
	mu      sync.Mutex                       // Mutex guarding the pending configurations
	known   map[string]string                // Digests, owned by the source refresh worker
	pending map[string]*config.Configuration // Pending configurations, keyed by full path to merge the latest one
}

// newWatcher creates a watcher.
func newWatcher(ctx context.Context, s *Source) *watcher {
	w := &watcher{}
	w.ctx, w.cancel = context.WithCancel(ctx)
	w.source = s
	w.chWatch = make(chan struct{}, 1)
	w.pending = make(map[string]*config.Configuration)
	s.cacheMu.Lock()
	w.known = maps.Clone(s.baseline)
	s.cacheMu.Unlock()
	if w.known == nil {
		w.known = make(map[string]string)
	}
	return w
}

// notice notifies a configuration change. It merges pending configurations by
// their full path so that the latest configuration of every dataId is delivered,
// even when two dataIds share a base name, and sends the signal without blocking
// so that the notification flow is not stalled.
func (w *watcher) notice(configuration *config.Configuration) {
	w.mu.Lock()
	w.pending[configuration.FullPath] = configuration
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
	for _, configuration := range w.pending {
		configs = append(configs, configuration)
	}
	w.pending = make(map[string]*config.Configuration)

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
