package node

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/utils/xcall"
)

// relationShardNum is the number of user binding relation shards (a power of two, so that the shard
// can be located with a bit operation).
const relationShardNum = 256

// One synchronous caller and at most 15 additional workers per scheduler.
const maxEventWorkers = 15

// relationShard is a shard of user binding relations.
//
// Relations are sharded by the low bits of the UID to dilute read-write lock contention; the struct
// is padded to a 64-byte cache line to eliminate false sharing between adjacent shards.
// Group users by kind within the shard to avoid allocating a map for each user.
type relationShard struct {
	rw        sync.RWMutex
	relations map[string]map[int64]*Actor
	_         [32]byte
}

// Scheduler is a scheduler.
//
// It is responsible for creating and destroying actors as well as maintaining the relations between
// users and actors and dispatching messages.
type Scheduler struct {
	delivery         context.Context
	stopDelivery     context.CancelFunc
	eventWorkers     chan struct{}
	broadcastTimeout time.Duration
	broadcasts       atomic.Uint64
	pendingTargets   atomic.Uint64
	broadcastNanos   atomic.Int64
	expiredTargets   atomic.Uint64
	node             *Node
	rw               sync.RWMutex // Protects the lifetime consistency of actors/kinds/routes
	actors           sync.Map
	routes           sync.Map
	kinds            sync.Map
	events           sync.Map                        // Event subscriptions of schedulable actors (cluster.Event → *eventEntity)
	shards           [relationShardNum]relationShard // Shards of the binding relations between users and actors
}

// kindEntity is a kind entity.
//
// It maintains the reference count of the schedulable actors of a kind and the set of routes
// registered by that kind. When the last actor is released, the scheduling routes are cleaned up
// precisely by the route set, avoiding a full scan of the route table.
type kindEntity struct {
	count  atomic.Int32 // Reference count of the schedulable actors of the kind
	routes sync.Map     // Set of routes registered by the kind (route int32 → struct{})
}

// eventEntity holds the schedulable actors that registered a handler for one event.
//
// Readers share an immutable snapshot until membership changes. Keep empty entities so a
// concurrent registration never adds a subscriber to an entity removed from the index.
type eventEntity struct {
	mu     sync.Mutex
	actors map[*Actor]struct{}
	cached atomic.Pointer[[]*Actor]
}

// newEventEntity creates an event entity subscribed by act.
func newEventEntity(act *Actor) *eventEntity {
	return &eventEntity{actors: map[*Actor]struct{}{act: {}}}
}

// add subscribes act to the event.
func (e *eventEntity) add(act *Actor) {
	e.mu.Lock()
	if _, ok := e.actors[act]; !ok {
		e.actors[act] = struct{}{}
		e.cached.Store(nil)
	}
	e.mu.Unlock()
}

// remove unsubscribes act from the event.
func (e *eventEntity) remove(act *Actor) {
	e.mu.Lock()
	if _, ok := e.actors[act]; ok {
		delete(e.actors, act)
		e.cached.Store(nil)
	}
	e.mu.Unlock()
}

// snapshot returns a read-only slice. Dispatch never holds the membership lock.
func (e *eventEntity) snapshot() []*Actor {
	if cached := e.cached.Load(); cached != nil {
		return *cached
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if cached := e.cached.Load(); cached != nil {
		return *cached
	}
	actors := make([]*Actor, 0, len(e.actors))
	for act := range e.actors {
		actors = append(actors, act)
	}
	e.cached.Store(&actors)
	return actors
}

// newScheduler creates a new scheduler for the given node server.
func newScheduler(node *Node) *Scheduler {
	s := &Scheduler{node: node, eventWorkers: make(chan struct{}, maxEventWorkers)}
	if node != nil && node.opts != nil {
		s.broadcastTimeout = node.opts.eventBroadcastTimeout
	}
	s.delivery, s.stopDelivery = context.WithCancel(context.Background())
	for i := range s.shards {
		s.shards[i].relations = make(map[string]map[int64]*Actor)
	}
	return s
}

// shard locates the binding relation shard for the given user ID.
func (s *Scheduler) shard(uid int64) *relationShard {
	return &s.shards[uint64(uid)&(relationShardNum-1)]
}

// spawn creates a new actor.
//
// It creates the actor, initializes its processor, registers it to the scheduler and then starts its
// message dispatch. It returns an error when the actor already exists or fails to be created.
func (s *Scheduler) spawn(creator Creator, opts ...ActorOption) (*Actor, error) {
	o := defaultActorOptions()
	for _, opt := range opts {
		opt(o)
	}

	if o.kind == "" || o.id == "" {
		return nil, errors.ErrInvalidArgument
	}

	if _, ok := s.load(o.kind, o.id); ok {
		return nil, errors.ErrActorExists
	}

	if o.wait && !s.node.doAddWait() {
		return nil, errors.ErrNodeShutdown
	}

	act := &Actor{}
	act.opts = o
	act.pid = o.kind + "/" + o.id
	act.scheduler = s
	act.state.Store(started)
	act.routes = make(map[int32]RouteHandler)
	act.rw = &sync.RWMutex{}
	act.taskQueue = queue.NewTasker(o.taskQueueSize, o.taskWriteTimeout)
	act.messageQueue = queue.NewQueue[Context](o.messageQueueSize, o.messageWriteTimeout)

	xcall.Call(func() {
		if act.processor = creator(act, o.args...); act.processor != nil {
			act.processor.Init()
		}
	})

	// The actor processor failed to be created.
	if act.processor == nil {
		act.destroy()
		return nil, errors.ErrActorCreateFailed
	}

	s.rw.Lock()

	if _, ok := s.load(o.kind, o.id); ok {
		s.rw.Unlock()
		act.destroy()
		return nil, errors.ErrActorExists
	}

	if act.opts.dispatch {
		val, ok := s.kinds.Load(act.Kind())
		if !ok {
			entity := &kindEntity{}
			for route := range act.routes {
				entity.routes.Store(route, struct{}{})
				s.routes.Store(route, act.Kind())
			}
			s.kinds.Store(act.Kind(), entity)
			val = entity
		}
		val.(*kindEntity).count.Add(1)
		act.registered.Store(true)
	}

	s.actors.Store(act.PID(), act)
	s.rw.Unlock()

	xcall.Go(act.dispatch)
	act.startProcessor()

	return act, nil
}

// kill kills an actor. It reports whether the actor was killed successfully.
func (s *Scheduler) kill(kind, id string) bool {
	if act, ok := s.remove(kind, id); ok {
		return act.destroy()
	} else {
		return false
	}
}

// remove removes the current actor by PID, as requested by Proxy.Kill.
func (s *Scheduler) remove(kind, id string) (*Actor, bool) {
	s.rw.Lock()
	value, ok := s.actors.LoadAndDelete(kind + "/" + id)
	s.rw.Unlock()
	if !ok {
		return nil, false
	}
	return value.(*Actor), true
}

// removeInstance removes only this incarnation. A stale handle cannot kill its successor.
func (s *Scheduler) removeInstance(act *Actor) bool {
	s.rw.Lock()
	removed := s.actors.CompareAndDelete(act.PID(), act)
	s.rw.Unlock()
	return removed
}

// load loads an actor. It returns the actor instance and whether the actor exists.
func (s *Scheduler) load(kind, id string) (*Actor, bool) {
	return s.doLoad(kind + "/" + id)
}

// doLoad loads an actor by its unique PID (kind/id). It returns the actor instance and whether the
// actor exists.
func (s *Scheduler) doLoad(pid string) (*Actor, bool) {
	if actor, ok := s.actors.Load(pid); ok {
		return actor.(*Actor), true
	}

	return nil, false
}

// bindActor establishes a binding relation between a user and an actor.
//
// The relation is written into an independent shard hashed by the UID, so that the global lock does
// not block the message dispatch of other users. It returns an error when the user ID is illegal or
// the actor does not exist or has been destroyed.
func (s *Scheduler) bindActor(uid int64, kind, id string) error {
	if uid == 0 {
		return errors.ErrIllegalOperation
	}

	act, ok := s.load(kind, id)
	if !ok {
		return errors.ErrNotFoundActor
	}

	var (
		relations map[int64]*Actor
		previous  *Actor
		sh        = s.shard(uid)
	)
	sh.rw.Lock()
	defer sh.rw.Unlock()

	if !act.started() {
		return errors.ErrActorNotStarted
	}
	relations = sh.relations[kind]
	previous = relations[uid]
	if previous == act {
		return nil
	}

	// Publish the reverse entry before the last state check. A destroy that missed
	// this entry has already changed the state. Keep the previous binding on failure.
	act.bindUser(uid)
	if !act.started() {
		act.unbindUser(uid)
		return errors.ErrActorNotStarted
	}
	if previous != nil {
		previous.unbindUser(uid)
	}
	if relations == nil {
		relations = make(map[int64]*Actor)
		sh.relations[kind] = relations
	}
	relations[uid] = act
	return nil
}

// unbindActor removes the current binding regardless of which actor owns it.
func (s *Scheduler) unbindActor(uid int64, kind string) error {
	if !s.doUnbindActor(uid, kind, nil) {
		return errors.ErrNotFoundActor
	}
	return nil
}

// unbindAllActor removes the remaining bindings one user shard at a time.
func (s *Scheduler) unbindAllActor(act *Actor) {
	act.binds.Range(func(k, _ any) bool {
		s.doUnbindActor(k.(int64), act.Kind(), act)
		return true
	})
}

// doUnbindActor updates both indexes under the same shard lock. During destruction
// only remove bindings that still belong to the actor being destroyed.
func (s *Scheduler) doUnbindActor(uid int64, kind string, expected *Actor) bool {
	var (
		relations map[int64]*Actor
		current   *Actor
		sh        = s.shard(uid)
	)
	sh.rw.Lock()
	defer sh.rw.Unlock()

	relations = sh.relations[kind]
	current = relations[uid]
	if current == nil || (expected != nil && current != expected) {
		return false
	}
	current.unbindUser(uid)
	delete(relations, uid)
	if len(relations) == 0 {
		delete(sh.relations, kind)
	}
	return true
}

// releaseKind releases a kind reference.
//
// When the last schedulable actor of a kind is destroyed, the kind and its route mapping are cleaned
// up to avoid accumulating stale entries.
func (s *Scheduler) releaseKind(kind string) {
	s.rw.Lock()
	defer s.rw.Unlock()

	val, ok := s.kinds.Load(kind)
	if !ok {
		return
	}

	entity := val.(*kindEntity)

	if entity.count.Add(-1) > 0 {
		return
	}

	s.kinds.Delete(kind)

	// Only clean up routes that still point to the current kind, avoiding the removal of route
	// mappings overwritten by another kind.
	entity.routes.Range(func(route, _ any) bool {
		s.routes.CompareAndDelete(route, kind)

		return true
	})
}

// subscribeEvent subscribes act to event so that dispatch visits only the subscribed actors.
func (s *Scheduler) subscribeEvent(event cluster.Event, act *Actor) {
	if value, ok := s.events.Load(event); ok {
		value.(*eventEntity).add(act)
		return
	}

	if value, loaded := s.events.LoadOrStore(event, newEventEntity(act)); loaded {
		value.(*eventEntity).add(act)
	}
}

// unsubscribeEvents unsubscribes act from every event it registered.
//
// It is called after the actor task queue has been closed, so an in-flight handler registration has
// either completed before it or been skipped by the started check; no subscription can be re-added
// after the removal.
func (s *Scheduler) unsubscribeEvents(act *Actor) {
	act.events.Range(func(key, _ any) bool {
		if event, ok := key.(cluster.Event); ok {
			if value, ok := s.events.Load(event); ok {
				value.(*eventEntity).remove(act)
			}
		}

		return true
	})
}

// loadActor returns the actor bound to a user.
//
// It is called for every dispatched message and locks the shard by UID read-only, avoiding cache
// line contention caused by the global lock under high-concurrency dispatch.
func (s *Scheduler) loadActor(uid int64, kind string) (*Actor, bool) {
	sh := s.shard(uid)

	sh.rw.RLock()
	act, ok := sh.relations[kind][uid]
	sh.rw.RUnlock()
	return act, ok
}

// dispatch dispatches a message. It dispatches to the request or event handling flow according to
// the context kind.
func (s *Scheduler) dispatch(ctx Context) error {
	if ctx.Kind() == Request {
		return s.dispatchRequest(ctx)
	} else {
		return s.dispatchEvent(ctx)
	}
}

// dispatchRequest dispatches a request. It locates the actor bound to the user by the route number
// and delivers the message. It returns an error when the user ID is illegal, the route is not
// registered or the user is not bound to an actor.
func (s *Scheduler) dispatchRequest(ctx Context) error {
	uid := ctx.UID()

	if uid == 0 {
		return errors.ErrMissingDispatchStrategy
	}

	kind, ok := s.routes.Load(ctx.Route())
	if !ok {
		return errors.ErrUnregisterRoute
	}

	act, ok := s.loadActor(uid, kind.(string))
	if !ok {
		log.Errorf("dispatch request failed, uid = %v route = %v kind = %v", uid, ctx.Route(), kind)
		return errors.ErrNotBindActor
	}

	return act.Next(ctx)
}

// dispatchEvent dispatches an event. It clones the context and delivers it to every schedulable
// actor subscribed to the event.
func (s *Scheduler) dispatchEvent(ctx Context) error {
	value, ok := s.events.Load(ctx.Event())
	if !ok {
		return nil
	}

	var (
		pending []eventDelivery
		start   = time.Now()
		actors  = value.(*eventEntity).snapshot()
	)
	if len(actors) == 0 {
		return nil
	}
	for _, act := range actors {
		c := ctx.Clone()
		if sent, err := act.enqueue(c, true, nil); err != nil {
			c.release()
		} else if !sent {
			pending = append(pending, eventDelivery{act, c})
		}
	}
	if len(pending) > 0 {
		s.pendingTargets.Add(uint64(len(pending)))
		if s.broadcastTimeout > 0 {
			delivery, cancel := context.WithDeadline(s.delivery, start.Add(s.broadcastTimeout))
			s.flushEvents(pending, delivery)
			cancel()
		} else {
			s.flushEvents(pending, nil)
		}
	}
	s.broadcastNanos.Add(int64(time.Since(start)))
	s.broadcasts.Add(1)
	return nil
}

// EventBroadcastStats reports cumulative actor fanout for the lifetime of a node.
type EventBroadcastStats struct {
	Broadcasts     uint64        // Completed broadcasts with at least one subscriber.
	PendingTargets uint64        // Targets that could not be delivered immediately.
	ExpiredTargets uint64        // Targets dropped because the shared deadline expired.
	Duration       time.Duration // Sum of completed broadcast durations.
}

// EventBroadcastStats returns an approximate snapshot, including concurrent broadcasts.
func (p *Proxy) EventBroadcastStats() EventBroadcastStats {
	s := p.node.scheduler
	return EventBroadcastStats{
		Broadcasts:     s.broadcasts.Load(),
		PendingTargets: s.pendingTargets.Load(),
		ExpiredTargets: s.expiredTargets.Load(),
		Duration:       time.Duration(s.broadcastNanos.Load()),
	}
}

type eventDelivery struct {
	actor *Actor
	ctx   Context
}

func (s *Scheduler) retryEvent(d eventDelivery, delivery context.Context) {
	if _, err := d.actor.enqueue(d.ctx, false, delivery); err != nil {
		if err == context.DeadlineExceeded {
			s.expiredTargets.Add(1)
		}
		d.ctx.release()
	}
}

// flushEvents joins all retries before the next synchronous dispatch. Each
// actor occurs once per snapshot. Concurrent broadcasts share the helper
// budget and always make progress on the calling goroutine.
func (s *Scheduler) flushEvents(pending []eventDelivery, delivery context.Context) {
	if len(pending) == 1 {
		s.retryEvent(pending[0], delivery)
		return
	}
	var (
		wg   sync.WaitGroup
		next atomic.Uint64
		work = func() {
			for {
				i := next.Add(1) - 1
				if i >= uint64(len(pending)) {
					return
				}
				s.retryEvent(pending[i], delivery)
			}
		}
	)
launch:
	for range min(len(pending)-1, cap(s.eventWorkers)) {
		select {
		case s.eventWorkers <- struct{}{}:
			wg.Go(func() {
				work()
				<-s.eventWorkers
			})
		default:
			break launch
		}
	}
	work()
	wg.Wait()
}
