package nacos

import (
	"time"

	"github.com/dobyte/due/v2/log"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
)

// Only the refresh loop changes scheduling state or publishes results.
// At most one pending and one running read per dataId are retained.
type refreshState struct {
	limit   int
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
	item     model.ConfigItem
	missing  bool
	priority bool
	stale    bool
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
		urgent:  make(map[string]refreshRead),
		pending: make(map[string]refreshRead),
		active:  make(map[string]*refreshRead),
		retries: make(map[string]listenerRetry),
		results: make(chan readResult, limit),
	}
}

// A callback invalidates the active generation even after its dirty flag
// has been consumed. Its replacement reads the latest dataId directly.
func (s *Source) invalidateRead(file string) {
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
	if _, urgent := q.urgent[file]; !read.priority && (urgent || active != nil && active.priority && !active.stale) {
		return
	}
	if active != nil && !active.stale {
		if active.missing == read.missing && active.item.Md5 == read.item.Md5 && !read.priority {
			return
		}
		active.stale = true
	}
	if read.priority {
		delete(q.pending, file)
		q.urgent[file] = read
	} else {
		q.pending[file] = read
	}
}

// Reserve a slot for callbacks and, in mixed mode, one for exact reads.
// Separate queues avoid walking the bulk backlog while only a reserved slot is free.
func (s *Source) startReads() {
	q := &s.refreshState
	s.launchReads(q.urgent, q.limit)
	s.launchReads(q.pending, q.limit-1)
}

func (s *Source) launchReads(pending map[string]refreshRead, limit int) {
	q := &s.refreshState
	for file, read := range pending {
		if s.ctx.Err() != nil || len(q.active) >= limit {
			return
		}
		if q.active[file] != nil {
			continue
		}
		delete(pending, file)
		q.active[file] = &read
		s.wg.Go(func() {
			content, err := s.fetchContent(s.ctx, file)
			select {
			case q.results <- readResult{file: file, content: content, err: err}:
			case <-s.ctx.Done():
			}
		})
	}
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
	if read.missing {
		if result.content == "" {
			s.confirmDeletion(result.file, s.activeWatchers())
		}
		return
	}
	s.publishItem(read.item, result.content, s.activeWatchers())
}
