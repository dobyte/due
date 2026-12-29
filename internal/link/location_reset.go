package link

import (
	"time"

	"github.com/dobyte/due/v2/locate"
)

// Redis can signal a gap without inserting synthetic events into the public
// stream. Other locators keep the ordinary Watcher contract.
type locationWatch struct {
	locate.Watcher
	reset func()
}

func (w locationWatch) Next() ([]*locate.Event, error) {
	advanced, ok := w.Watcher.(interface {
		NextWithReset() ([]*locate.Event, bool, error)
	})
	if !ok {
		return w.Watcher.Next()
	}
	batch, reset, err := advanced.NextWithReset()
	if reset && err == nil {
		w.reset()
	}
	return batch, err
}

func (l *GateLinker) resetLocations() {
	l.bindMu.Lock()
	clear(l.binding)
	l.sources.Range(func(key, _ any) bool {
		value, _ := l.sources.LoadAndDelete(key)
		if pending, ok := value.(*gateLookup); ok {
			pending.reset = true
			pending.finish(nil)
		}
		return true
	})
	l.bindMu.Unlock()
}

// A missing endpoint tells us nothing about who owns a user. Evict the
// route, retaining any local wait until a lookup or notification resolves it.
func (l *NodeLinker) evictRoute(uid int64, name, nid string) {
	var (
		sh  = l.shard(uid)
		key = nodeKey{uid: uid, name: name}
	)
	sh.rw.Lock()
	if sh.sources[name][uid] == nid {
		l.evictLocked(sh, key)
	}
	sh.rw.Unlock()
}

func (l *NodeLinker) evictLocked(sh *sourceShard, key nodeKey) {
	sh.finishReadLocked(key, nil)
	sources := sh.sources[key.name]
	if nid, ok := sources[key.uid]; ok && nid == l.opts.ID && l.opts.DoneHandler != nil {
		sh.held[key] = struct{}{}
	}
	delete(sources, key.uid)
	if len(sources) == 0 {
		delete(sh.sources, key.name)
	}
}

func (l *NodeLinker) resetLocations() {
	var held bool
	for i := range l.shards {
		sh := &l.shards[i]
		sh.rw.Lock()
		for key := range sh.reads {
			sh.finishReadLocked(key, nil)
		}
		for _, change := range sh.changes {
			change.contested = true
		}
		// Gate and Mesh have no local waits. Only Node needs to inspect
		// cached owners before dropping all groups in this shard.
		if l.opts.DoneHandler != nil {
			for name, sources := range sh.sources {
				for uid, nid := range sources {
					if nid == l.opts.ID {
						sh.held[nodeKey{uid: uid, name: name}] = struct{}{}
					}
				}
			}
		}
		clear(sh.sources)
		held = held || len(sh.held) > 0
		sh.rw.Unlock()
	}
	if held {
		l.scheduleChecks()
	}
}

// Recheck local waits even for users who never send another message.
// Coalesce resets into one cancellable worker, joined by NodeLinker.Close.
func (l *NodeLinker) scheduleChecks() {
	l.checksMu.Lock()
	defer l.checksMu.Unlock()
	if l.checking {
		l.checkAgain = true
		return
	}
	if !l.watches.begin() {
		return
	}
	l.checking = true
	go l.checkLocations()
}

func (l *NodeLinker) checkLocations() {
	defer l.watches.finish(nil)
	var (
		ctx   = l.watches.ctx
		delay = 100 * time.Millisecond
	)
	for {
		retry := false
		for i := range l.shards {
			var (
				keys []nodeKey
				sh   = &l.shards[i]
			)
			sh.rw.RLock()
			keys = make([]nodeKey, 0, len(sh.held))
			for key := range sh.held {
				keys = append(keys, key)
			}
			sh.rw.RUnlock()
			for _, key := range keys {
				if ctx.Err() != nil {
					return
				}
				_, _ = l.LocateNode(ctx, key.uid, key.name)
			}
			// A read invalidated twice can also return "not found". Only
			// confirmed ownership changes actually resolve the held wait.
			sh.rw.RLock()
			retry = retry || len(sh.held) > 0
			sh.rw.RUnlock()
		}
		l.checksMu.Lock()
		if !retry && !l.checkAgain {
			l.checking = false
			l.checksMu.Unlock()
			return
		}
		l.checkAgain = false
		l.checksMu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(2*delay, 3*time.Second)
		}
	}
}
