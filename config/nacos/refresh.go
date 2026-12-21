package nacos

import (
	"strings"
	"sync"
	"time"

	"github.com/dobyte/due/v2/config"
	"github.com/dobyte/due/v2/log"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/util"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

// The SDK dispatches callbacks in separate goroutines without a revision.
// Coalesce invalidations and let a single worker read the current value. A
// delayed callback can trigger another read, but cannot publish its old payload.
func (s *Source) onChange(_, _, file, _ string) {
	if s.closed.Load() || s.opts.mode == config.WriteOnly || (s.ctx != nil && s.ctx.Err() != nil) {
		return
	}
	s.invalidateCache(file)
	if s.wake == nil {
		return
	}
	s.dirtyMu.Lock()
	s.dirty[file] = struct{}{}
	s.dirtyMu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// The worker owns all listener registrations, including those made on an
// externally owned client. Failed cancellations remain registered for retry.
func (s *Source) refresh() {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	defer func() {
		s.stopWatchers()
		for file := range s.listening {
			if err := s.cancelListen(file); err != nil && s.closeErr == nil {
				s.closeErr = err
			}
		}
	}()
	s.search()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.search()
		case <-s.rescan:
			s.search()
		case <-s.wake:
			s.refreshDirty(nil)
		}
	}
}

// A callback supersedes any outstanding deletion probe for the same file.
func (s *Source) refreshDirty(missing map[string]struct{}) {
	var (
		files    map[string]struct{}
		watchers []*watcher
	)
	s.dirtyMu.Lock()
	files = s.dirty
	s.dirty = make(map[string]struct{})
	s.dirtyMu.Unlock()
	watchers = s.activeWatchers()
	for file := range files {
		delete(missing, file)
		if s.ctx.Err() != nil {
			return
		}
		if len(watchers) == 0 {
			continue
		}
		if _, ok := s.listening[file]; !ok {
			// A successful Store may have created a new dataId.
			select {
			case s.rescan <- struct{}{}:
			default:
			}
			continue
		}
		s.refreshItem(model.ConfigItem{DataId: file}, watchers)
	}
}

func (s *Source) activeWatchers() []*watcher {
	var watchers []*watcher
	s.watchers.Range(func(key, _ any) bool {
		w := key.(*watcher)
		if w.ctx.Err() == nil {
			watchers = append(watchers, w)
		}
		return true
	})
	return watchers
}

func (s *Source) cancelListen(file string) error {
	err := s.opts.client.CancelListenConfig(vo.ConfigParam{DataId: file, Group: s.opts.groupName})
	if err != nil {
		log.Warnf("cancel listen %s failed: %v", file, err)
		return err
	}
	delete(s.listening, file)
	return nil
}

func (s *Source) reconcileItem(item model.ConfigItem, watchers []*watcher) {
	file := item.DataId
	if _, ok := s.listening[file]; !ok {
		err := s.opts.client.ListenConfig(vo.ConfigParam{DataId: file, Group: s.opts.groupName, OnChange: s.onChange})
		if err != nil {
			log.Warnf("listen %s failed: %v", file, err)
		} else {
			s.listening[file] = struct{}{}
		}
	}
	for _, w := range watchers {
		if item.Md5 == "" || !strings.EqualFold(w.known[file], item.Md5) {
			s.refreshItem(item, watchers)
			break
		}
	}
}

// An unavailable wildcard catalog must not prevent point reads or listener
// registration for exact names. Only a complete scan can imply deletions.
func (s *Source) search() {
	var (
		watchers = s.activeWatchers()
		present  = make(map[string]struct{})
		missing  = make(map[string]struct{})
	)
	for _, item := range s.fixedItems() {
		if s.ctx.Err() != nil {
			return
		}
		if _, ok := present[item.DataId]; !ok {
			present[item.DataId] = struct{}{}
			s.reconcileItem(item, watchers)
		}
	}
	if len(s.opts.files) > 0 && !s.patternMode {
		return
	}
	items, err := s.discover(s.ctx)
	if err != nil {
		if !s.searchFailed && s.ctx.Err() == nil {
			log.Warnf("search config list failed: %v", err)
		}
		s.searchFailed = true
		return
	}
	if s.searchFailed {
		s.searchFailed = false
		log.Infof("search config list recovered")
	}
	for _, item := range items {
		if s.ctx.Err() != nil {
			return
		}
		if _, ok := present[item.DataId]; !ok {
			present[item.DataId] = struct{}{}
			s.reconcileItem(item, watchers)
		}
	}
	// A deletion and insertion between pages can preserve both the count
	// and uniqueness while skipping a live file. Confirm each missing name
	// once, including startup values whose listener was never installed.
	for file := range s.listening {
		if _, ok := present[file]; !ok {
			missing[file] = struct{}{}
		}
	}
	for _, w := range watchers {
		for file := range w.known {
			if _, ok := present[file]; !ok {
				missing[file] = struct{}{}
			}
		}
	}
	s.confirmMissing(missing, watchers)
}

// Reserve one read slot for listener callbacks. Only this goroutine owns
// listener state and watcher digests, including while probes are running.
func (s *Source) confirmMissing(missing map[string]struct{}, watchers []*watcher) {
	if len(missing) == 0 {
		return
	}
	type result struct {
		file  string
		empty bool
		err   error
	}
	var (
		wg        sync.WaitGroup
		remaining = len(missing)
		jobs      = make(chan string, len(missing))
		results   = make(chan result, loadConcurrency)
	)
	for file := range missing {
		jobs <- file
	}
	close(jobs)
	defer wg.Wait()
	for range min(loadConcurrency-1, len(missing)) {
		wg.Go(func() {
			for file := range jobs {
				if s.ctx.Err() != nil {
					return
				}
				content, err := s.fetchContent(s.ctx, file)
				select {
				case results <- result{file: file, empty: content == "", err: err}:
				case <-s.ctx.Done():
					return
				}
			}
		})
	}

	for remaining > 0 {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
			s.refreshDirty(missing)
		case res := <-results:
			remaining--
			file := res.file
			if res.err != nil {
				log.Warnf("confirm deletion of config %s failed: %v", file, res.err)
				continue
			}
			if _, ok := missing[file]; !ok || !res.empty || s.ctx.Err() != nil {
				continue
			}
			// The wake signal and a result may become ready together.
			s.dirtyMu.Lock()
			_, dirty := s.dirty[file]
			s.dirtyMu.Unlock()
			if dirty {
				continue
			}
			if _, ok := s.listening[file]; ok {
				_ = s.cancelListen(file)
				s.invalidateCache(file)
			}
			for _, w := range watchers {
				s.remove(w, file)
			}
		}
	}
}

func (s *Source) remove(w *watcher, file string) {
	if _, ok := w.known[file]; !ok {
		return
	}
	delete(w.known, file)
	s.invalidateCache(file)
	cfg := s.conv(file, "")
	cfg.Deleted = true
	w.notice(cfg, "")
}

func (s *Source) refreshItem(item model.ConfigItem, watchers []*watcher) {
	file := item.DataId
	content, err := s.fetchContent(s.ctx, file)
	if err != nil {
		log.Warnf("refresh config %s failed: %v", file, err)
		return
	}
	// The SDK returns empty content for a missing exact dataId. For a
	// discovered file, only a complete catalog can confirm removal.
	if content == "" {
		if s.exactFile(file) {
			for _, w := range watchers {
				s.remove(w, file)
			}
		}
		return
	}
	digest := util.Md5(content)
	if !s.opts.openKMS && item.Md5 != "" && !strings.EqualFold(item.Md5, digest) {
		return
	}
	for _, w := range watchers {
		if w.known[file] != digest {
			w.known[file] = digest
			w.notice(s.conv(file, content), digest)
		}
	}
}

func (s *Source) exactFile(file string) bool {
	for _, entry := range s.opts.files {
		if entry == file {
			return true
		}
	}
	return false
}
