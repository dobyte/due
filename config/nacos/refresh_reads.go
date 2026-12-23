package nacos

import (
	"slices"
	"time"

	"github.com/dobyte/due/v2/log"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
)

// Only the refresh loop changes scheduling state or publishes results.
// At most one pending and one running read per dataId are retained.
type refreshState struct {
	limit   int // maximum concurrent non-exact reads
	exact   map[string]refreshRead
	pending map[string]refreshRead
	urgent  map[string]refreshRead
	active  map[string]*refreshRead
	retries map[string]listenerRetry
	results chan readResult
}

type listenerRetry struct {
	next  time.Time
	delay time.Duration
}

type refreshRead struct {
	generation uint64 // only watchers registered before the read may receive it
	exact      bool
	item       model.ConfigItem
	missing    bool
	priority   bool
	stale      bool
}

type readResult struct {
	file    string
	content string
	err     error
}

func newRefreshState(exact bool) refreshState {
	limit := loadConcurrency
	if exact {
		limit--
	}
	return refreshState{
		limit:   limit,
		exact:   make(map[string]refreshRead),
		urgent:  make(map[string]refreshRead),
		pending: make(map[string]refreshRead),
		active:  make(map[string]*refreshRead),
		retries: make(map[string]listenerRetry),
		results: make(chan readResult, loadConcurrency),
	}
}

// A callback invalidates the active generation even after its dirty flag
// has been consumed. Its replacement reads the latest dataId directly.
func (s *Source) invalidateRead(file string) {
	delete(s.refreshState.exact, file)
	delete(s.refreshState.pending, file)
	delete(s.refreshState.urgent, file)
	if read := s.refreshState.active[file]; read != nil {
		read.stale = true
	}
}

func (s *Source) updateCatalogRead(item model.ConfigItem) {
	file := item.DataId
	if read, ok := s.refreshState.pending[file]; ok && (read.missing || read.item.Md5 != item.Md5) {
		delete(s.refreshState.pending, file)
	}
	if read := s.refreshState.active[file]; read != nil && !read.priority && (read.missing || read.item.Md5 != item.Md5) {
		read.stale = true
	}
}

func (s *Source) queueRead(read refreshRead) {
	var (
		q      = &s.refreshState
		file   = read.item.DataId
		active = q.active[file]
	)
	if _, urgent := q.urgent[file]; !read.priority && urgent {
		return
	}
	if active != nil && !active.stale {
		// A new watcher may have requested another calibration while an
		// identical read was running. Keep a follow-up for that watcher.
		if !read.priority && (active.priority || active.missing == read.missing && active.item.Md5 == read.item.Md5) {
			if active.generation == s.watchSeq.Load() {
				return
			}
		} else {
			active.stale = true
		}
	}
	if read.priority {
		delete(q.pending, file)
		delete(q.exact, file)
		q.urgent[file] = read
	} else if read.exact {
		q.exact[file] = read
	} else {
		q.pending[file] = read
	}
}

// Reserve a slot for callbacks and, in mixed mode, one for exact reads.
// Count wildcard work separately so an exact read never consumes its reserve.
func (s *Source) startReads() {
	var (
		q     = &s.refreshState
		wild  int
		limit = loadConcurrency - 1
	)
	for _, r := range q.active {
		if !r.exact {
			wild++
		}
		if r.priority {
			limit = loadConcurrency
		}
	}
	before := len(q.active)
	wild = s.launchReads(q.urgent, wild, loadConcurrency)
	if len(q.active) > before {
		limit = loadConcurrency
	}
	s.launchReads(q.exact, wild, limit)
	s.launchReads(q.pending, wild, limit)
}

func (s *Source) launchReads(pending map[string]refreshRead, wild, limit int) int {
	q := &s.refreshState
	for file, read := range pending {
		if s.ctx.Err() != nil || len(q.active) >= limit {
			break
		}
		if !read.exact {
			if read.priority && wild >= q.limit {
				continue
			}
			if !read.priority && wild >= q.limit-1 {
				break
			}
		}
		if q.active[file] != nil {
			continue
		}
		if !read.exact {
			wild++
		}
		delete(pending, file)
		read.generation = s.watchSeq.Load()
		q.active[file] = &read
		s.wg.Go(func() {
			content, err := s.fetchContent(s.ctx, file)
			select {
			case q.results <- readResult{file: file, content: content, err: err}:
			case <-s.ctx.Done():
			}
		})
	}
	return wild
}

func (s *Source) completeRead(result readResult) {
	var (
		q    = &s.refreshState
		read = q.active[result.file]
	)
	delete(q.active, result.file)
	if s.ctx.Err() != nil || read.stale {
		return
	}
	if result.err != nil {
		log.Warnf("refresh config %s failed: %v", result.file, result.err)
		return
	}
	// The registration order is immutable. A late read must not roll
	// back the startup snapshot of a watcher that joined during SDK I/O.
	watchers := s.activeWatchers()
	watchers = slices.DeleteFunc(watchers, func(w *watcher) bool { return w.generation > read.generation })
	if read.missing {
		if result.content == "" && read.generation == s.watchSeq.Load() {
			s.confirmDeletion(result.file, watchers)
		}
		return
	}
	s.publishItem(read.item, result.content, watchers)
}
