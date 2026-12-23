package redis

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/locate"
	"github.com/dobyte/due/v2/log"
	"github.com/redis/go-redis/v9"
)

// state is the watcher state.
type state int32

const (
	stateRunning state = 1 // Running state
	stateStopped state = 2 // Stopped state
)

// Sequence numbers identify the exact boundary at which queue overflow
// lost events, including when a consumer already took an older event.
type queuedEvent struct {
	seq   uint64
	event *locate.Event
}

// watcher is a locate watcher.
type watcher struct {
	idx        int64              // Watcher index
	ctx        context.Context    // Context
	cancel     context.CancelFunc // Cancel function
	watcherMgr *watcherMgr        // Watch manager
	mu         sync.Mutex
	state      state  // Watcher state
	sent       uint64 // Only the manager's receive loop publishes.
	received   atomic.Uint64
	chEvent    chan queuedEvent // Event channel
}

// newWatcher creates a locate watcher.
func newWatcher(wm *watcherMgr, idx int64) *watcher {
	w := &watcher{}
	w.idx = idx
	w.state = stateRunning
	w.watcherMgr = wm
	w.ctx, w.cancel = context.WithCancel(wm.ctx)
	w.chEvent = make(chan queuedEvent, 1024)

	return w
}

// A nil queue entry marks the boundary between two subscriptions. Only
// the manager publishes here. Keep the drop-oldest policy on overflow and
// signal the gap even if the dropped entry was itself a reset marker.
func (w *watcher) notify(event *locate.Event) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state != stateRunning {
		return
	}
	w.sent++
	entry := queuedEvent{seq: w.sent, event: event}
	select {
	case w.chEvent <- entry:
		return
	default:
	}
	select {
	case <-w.chEvent:
	default:
	}
	w.chEvent <- entry
}

// Next keeps the original event-only contract for callers that do not
// maintain a cache. A reset never appears as a synthetic location event.
func (w *watcher) Next() ([]*locate.Event, error) {
	for {
		events, reset, err := w.NextWithReset()
		if !reset || len(events) > 0 {
			return events, err
		}
	}
}

// NextWithReset reports a gap in the event stream to cache-aware consumers.
func (w *watcher) NextWithReset() ([]*locate.Event, bool, error) {
	if w.ctx.Err() != nil {
		return nil, false, errors.ErrWatcherStopped
	}
	select {
	case <-w.ctx.Done():
		return nil, false, errors.ErrWatcherStopped
	case entry, ok := <-w.chEvent:
		if !ok || w.ctx.Err() != nil {
			return nil, false, errors.ErrWatcherStopped
		}
		overflow := w.received.Swap(entry.seq)+1 != entry.seq
		if entry.event == nil {
			return nil, true, nil
		}
		return []*locate.Event{entry.event}, overflow, nil
	}
}

// Stop stops the watcher.
//
// It returns an error when the watcher is stopped repeatedly.
func (w *watcher) Stop() error {
	w.mu.Lock()
	if w.state == stateStopped {
		w.mu.Unlock()
		return errors.ErrIllegalOperation
	}

	w.state = stateStopped
	w.cancel()
	close(w.chEvent)
	w.mu.Unlock()

	w.watcherMgr.recycle(w.idx)

	return nil
}

const subscribeTimeout = 5 * time.Second

// One receiver per channel set. ready is replaced on disconnect, and
// closed only after all SUBSCRIBE replies have been observed.
type watcherMgr struct {
	ctx        context.Context
	cancel     context.CancelFunc
	locator    *Locator
	key        string
	channels   []string
	rw         sync.RWMutex
	done       chan struct{}
	ready      chan struct{}
	initialErr error
	idx        int64
	stopped    bool
	watchers   map[int64]*watcher
}

func newWatcherMgr(l *Locator, key string, kinds ...string) *watcherMgr {
	ctx, cancel := context.WithCancel(l.ctx)
	wm := &watcherMgr{
		ctx:      ctx,
		cancel:   cancel,
		locator:  l,
		key:      key,
		channels: make([]string, 0, len(kinds)),
		done:     make(chan struct{}),
		ready:    make(chan struct{}),
		watchers: make(map[int64]*watcher),
	}
	for _, kind := range kinds {
		wm.channels = append(wm.channels, fmt.Sprintf(clusterEventKey, l.opts.prefix, l.opts.db, kind))
	}
	return wm
}

func (wm *watcherMgr) fork() (*watcher, <-chan struct{}) {
	wm.rw.Lock()
	defer wm.rw.Unlock()
	if wm.stopped {
		return nil, nil
	}
	wm.idx++
	w := newWatcher(wm, wm.idx)
	wm.watchers[w.idx] = w
	return w, wm.ready
}

func (wm *watcherMgr) watch() {
	defer close(wm.done)
	var (
		initial = true
		delay   = 100 * time.Millisecond
	)
	for wm.ctx.Err() == nil {
		sub, err := wm.subscribe()
		if initial && err != nil {
			wm.initialErr = err
			close(wm.ready)
			return
		}
		if err == nil {
			if !initial {
				wm.broadcast(nil)
			}
			initial = false
			close(wm.ready)
			err = wm.receive(sub)
			wm.rw.Lock()
			wm.ready = make(chan struct{})
			wm.rw.Unlock()
			delay = 100 * time.Millisecond
		}
		if wm.ctx.Err() != nil {
			return
		}
		log.Warnf("location subscription interrupted, retrying in %v: %v", delay, err)
		select {
		case <-wm.ctx.Done():
			return
		case <-time.After(delay):
			delay = min(delay*2, 3*time.Second)
		}
	}
}

// Subscribe only writes the command. Wait for the server to acknowledge
// every channel before publishing readiness, including on reconnect.
func (wm *watcherMgr) subscribe() (*redis.PubSub, error) {
	ctx, cancel := context.WithTimeout(wm.ctx, subscribeTimeout)
	defer cancel()
	var (
		sub      = wm.locator.opts.client.Subscribe(ctx)
		closeSub = sync.OnceFunc(func() { _ = sub.Close() })
		detach   = context.AfterFunc(ctx, closeSub)
	)
	err := sub.Subscribe(ctx, wm.channels...)
	if err == nil {
		err = wm.awaitSubscriptions(ctx, sub)
	}
	if !detach() || err != nil || ctx.Err() != nil {
		closeSub()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return sub, nil
}

func (wm *watcherMgr) awaitSubscriptions(ctx context.Context, sub *redis.PubSub) error {
	pending := make(map[string]struct{}, len(wm.channels))
	for _, channel := range wm.channels {
		pending[channel] = struct{}{}
	}
	for len(pending) > 0 {
		reply, err := sub.Receive(ctx)
		if err != nil {
			return err
		}
		switch v := reply.(type) {
		case *redis.Subscription:
			if v.Kind == "subscribe" {
				delete(pending, v.Channel)
			}
		case *redis.Message:
			wm.dispatch(v)
		}
	}
	return nil
}

func (wm *watcherMgr) receive(sub *redis.PubSub) error {
	var (
		closeSub = sync.OnceFunc(func() { _ = sub.Close() })
		detach   = context.AfterFunc(wm.ctx, closeSub)
	)
	defer func() { detach(); closeSub() }()
	for wm.ctx.Err() == nil {
		value, err := sub.Receive(wm.ctx)
		if err != nil {
			return err
		}
		if msg, ok := value.(*redis.Message); ok {
			wm.dispatch(msg)
		}
	}
	return wm.ctx.Err()
}

func (wm *watcherMgr) dispatch(msg *redis.Message) {
	event, err := unmarshal([]byte(msg.Payload))
	if err != nil {
		log.Errorf("invalid location event: %v", err)
		return
	}
	wm.broadcast(event)
}

func (wm *watcherMgr) recycle(idx int64) {
	wm.rw.Lock()
	delete(wm.watchers, idx)
	if len(wm.watchers) > 0 {
		wm.rw.Unlock()
		return
	}
	wm.stopped = true
	wm.locator.watchers.CompareAndDelete(wm.key, wm)
	wm.rw.Unlock()
	wm.cancel()
	<-wm.done
}

func (wm *watcherMgr) broadcast(event *locate.Event) {
	wm.rw.RLock()
	for _, w := range wm.watchers {
		if event == nil {
			w.notify(nil)
			continue
		}
		copyEvent := *event
		w.notify(&copyEvent)
	}
	wm.rw.RUnlock()
}
