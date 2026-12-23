package nacos

import (
	"strings"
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
	if s.wake == nil {
		s.invalidateCache(file)
		return
	}
	s.dirtyMu.Lock()
	s.dirty[file] = struct{}{}
	s.invalidateCache(file)
	s.dirtyMu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// The worker owns all listener registrations, including those made on an
// externally owned client. Failed cancellations remain registered for retry.
func (s *Source) refresh() {
	var (
		scan    <-chan catalogResult
		changed map[string]struct{}
		rescan  bool
		ticker  = time.NewTicker(refreshInterval)
		retries = time.NewTicker(time.Second)
	)
	defer ticker.Stop()
	defer retries.Stop()
	defer func() {
		s.stopWatchers()
		for file := range s.listening {
			if err := s.cancelListen(file); err != nil && s.closeErr == nil {
				s.closeErr = err
			}
		}
	}()
	s.refreshExact()
	scan = s.startScan()
	for {
		s.startReads()
		select {
		case result := <-s.refreshState.results:
			s.completeRead(result)
		case <-retries.C:
			s.retryListeners()
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.refreshExact()
			if scan == nil {
				scan = s.startScan()
			}
		case <-s.rescan:
			s.refreshExact()
			if scan == nil {
				scan = s.startScan()
			} else {
				rescan = true
			}
		case <-s.wake:
			if scan != nil && changed == nil {
				changed = make(map[string]struct{})
			}
			s.refreshDirty(changed)
		case result := <-scan:
			scan = nil
			if s.ctx.Err() != nil {
				return
			}
			s.applyCatalog(result, changed)
			changed = nil
			if rescan {
				rescan = false
				scan = s.startScan()
			}
		}
	}
}

type catalogResult struct {
	items []model.ConfigItem
	err   error
}

// At most one scan runs per worker. Only discovery touches the SDK here.
// The buffered result lets Close join a non-cancellable search after refresh exits.
func (s *Source) startScan() <-chan catalogResult {
	if s.ctx.Err() != nil || len(s.opts.files) > 0 && !s.patternMode {
		return nil
	}
	result := make(chan catalogResult, 1)
	s.wg.Go(func() {
		items, err := s.discover(s.ctx)
		result <- catalogResult{items: items, err: err}
	})
	return result
}

// A callback supersedes any outstanding deletion probe for the same file.
func (s *Source) refreshDirty(changed map[string]struct{}) {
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
		s.invalidateRead(file)
		if changed != nil {
			changed[file] = struct{}{}
		}
		if s.ctx.Err() != nil {
			return
		}
		// A delayed callback or Store can revive a file whose listener was
		// just canceled. Re-register before the point read even if listing is down.
		if len(s.opts.files) == 0 || s.matchFile(file) {
			s.reconcileItem(model.ConfigItem{DataId: file}, watchers, true)
		}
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

func (s *Source) ensureListener(file string) {
	if _, ok := s.listening[file]; ok {
		return
	}
	retry := s.refreshState.retries[file]
	if time.Now().Before(retry.next) {
		return
	}
	err := s.opts.client.ListenConfig(vo.ConfigParam{
		DataId: file, Group: s.opts.groupName, OnChange: s.onChange,
	})
	if err != nil {
		log.Warnf("listen %s failed: %v", file, err)
		retry.delay = min(max(time.Second, 2*retry.delay), 30*time.Second)
		retry.next = time.Now().Add(retry.delay)
		s.refreshState.retries[file] = retry
		return
	}
	delete(s.refreshState.retries, file)
	s.listening[file] = struct{}{}
}

func (s *Source) retryListeners() {
	if len(s.refreshState.retries) == 0 {
		return
	}
	watchers := s.activeWatchers()
	for file, retry := range s.refreshState.retries {
		if s.ctx.Err() != nil {
			return
		}
		if !time.Now().Before(retry.next) {
			// Re-read after registration even if the catalog is unavailable.
			s.reconcileItem(model.ConfigItem{DataId: file}, watchers, true)
		}
	}
}

func (s *Source) reconcileItem(item model.ConfigItem, watchers []*watcher, priority bool) {
	file := item.DataId
	s.ensureListener(file)
	for _, w := range watchers {
		if item.Md5 != "" && strings.EqualFold(w.known[file], item.Md5) {
			continue
		}
		if s.exactFile(file) {
			content, err := s.fetchContent(s.ctx, file)
			if err != nil {
				log.Warnf("refresh config %s failed: %v", file, err)
				return
			}
			s.publishItem(item, content, watchers)
		} else {
			s.queueRead(refreshRead{item: item, priority: priority})
		}
		return
	}
}

func (s *Source) refreshExact() {
	watchers := s.activeWatchers()
	for _, item := range s.fixedItems() {
		if s.ctx.Err() != nil {
			return
		}
		s.reconcileItem(item, watchers, false)
	}
}

// Exact names have their own refresh path. A callback processed after the
// scan began supersedes that scan's digest and any inferred deletion.
func (s *Source) applyCatalog(result catalogResult, changed map[string]struct{}) {
	if err := result.err; err != nil {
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
	var (
		watchers = s.activeWatchers()
		present  = make(map[string]struct{}, len(result.items))
		missing  = make(map[string]struct{})
	)
	for file := range changed {
		present[file] = struct{}{}
	}
	for _, item := range s.fixedItems() {
		present[item.DataId] = struct{}{}
	}
	for _, item := range result.items {
		if s.ctx.Err() != nil {
			return
		}
		if _, ok := present[item.DataId]; !ok {
			present[item.DataId] = struct{}{}
			s.updateCatalogRead(item)
			s.reconcileItem(item, watchers, false)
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
	for file := range s.refreshState.retries {
		if _, ok := present[file]; !ok {
			missing[file] = struct{}{}
		}
	}
	for file := range missing {
		s.queueRead(refreshRead{item: model.ConfigItem{DataId: file}, missing: true})
	}
}

func (s *Source) confirmDeletion(file string, watchers []*watcher) {
	s.dirtyMu.Lock()
	_, dirty := s.dirty[file]
	s.dirtyMu.Unlock()
	if dirty || s.ctx.Err() != nil {
		return
	}
	if _, ok := s.listening[file]; ok {
		_ = s.cancelListen(file)
		s.invalidateCache(file)
	}
	// Cancellation can itself cause a callback. Never hold dirtyMu over SDK I/O.
	s.dirtyMu.Lock()
	defer s.dirtyMu.Unlock()
	if _, dirty := s.dirty[file]; dirty || s.ctx.Err() != nil {
		return
	}
	delete(s.refreshState.retries, file)
	for _, w := range watchers {
		s.remove(w, file)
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

// A queued callback invalidates reads, including empty responses. Serialize
// the last check with onChange so a callback cannot slip past publication.
func (s *Source) publishItem(item model.ConfigItem, content string, watchers []*watcher) {
	file := item.DataId
	s.dirtyMu.Lock()
	defer s.dirtyMu.Unlock()
	if _, dirty := s.dirty[file]; dirty || s.ctx.Err() != nil {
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
