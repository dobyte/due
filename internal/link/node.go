package link

import (
	"context"
	"sync"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/dispatcher"
	"github.com/dobyte/due/v2/internal/packetbuf"
	"github.com/dobyte/due/v2/internal/transporter/node"
	"github.com/dobyte/due/v2/locate"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/packet"
	"github.com/dobyte/due/v2/registry"
)

// sourceShardNum is the number of shards in the user source node cache. It is a power of two so
// that a bitwise AND can select a shard.
const sourceShardNum = 256

// sourceShard is one shard of the user source node cache.
//
// Shards are selected by hashing the low bits of the UID to reduce contention on the read-write
// lock. The trailing padding fills the struct up to a 64-byte cache line so that adjacent shards
// do not suffer from false sharing.
type sourceShard struct {
	rw      sync.RWMutex
	sources map[string]map[int64]string // Group -> UID -> instance ID
	reads   map[nodeKey]*nodeRead
	changes map[nodeKey]*nodeChange
	held    map[nodeKey]struct{} // Evicted local routes still counted until ownership is confirmed.
	_       [8]byte
}

type nodeKey struct {
	uid  int64
	name string
}

// Concurrent misses share a generation until a write or notification invalidates it.
type nodeRead struct {
	done    chan struct{} // Allocated only when a second caller joins.
	err     error         // Published to current waiters by closing done.
	removed map[string]struct{}
}

type nodeChange struct {
	nid       string
	active    int
	contested bool
}

type NodeLinker struct {
	encoder    packetbuf.Encoder
	watches    *watchGroup                 // Watch lifetime
	opts       *Options                    // Options
	builder    *node.Builder               // Builder
	dispatcher *dispatcher.Dispatcher      // Dispatcher
	shards     [sourceShardNum]sourceShard // User source node cache shards
	checksMu   sync.Mutex
	checking   bool
	checkAgain bool
}

func NewNodeLinker(ctx context.Context, opts *Options) *NodeLinker {
	l := &NodeLinker{
		watches:    newWatchGroup(ctx),
		opts:       opts,
		dispatcher: dispatcher.NewDispatcher(opts.Dispatch),
		builder: node.NewBuilder(&node.ClientOptions{
			ID:                opts.ID,
			Kind:              opts.Kind,
			ConnNum:           opts.ConnNum,
			CallTimeout:       opts.CallTimeout,
			DialTimeout:       opts.DialTimeout,
			DialRetryTimes:    opts.DialRetryTimes,
			WriteTimeout:      opts.CommandWriteTimeout,
			WriteQueueSize:    opts.CommandQueueSize,
			FaultRecoveryTime: opts.FaultRecoveryTime,
		}),
	}

	for i := range l.shards {
		sh := &l.shards[i]
		sh.sources = make(map[string]map[int64]string)
		sh.reads = make(map[nodeKey]*nodeRead)
		sh.changes = make(map[nodeKey]*nodeChange)
		sh.held = make(map[nodeKey]struct{})
	}

	return l
}

// Drain finishes outbound writes after the gate has stopped producing events.
// It must be followed by Close even when the deadline expires.
func (l *NodeLinker) Drain(ctx context.Context) error {
	return l.builder.Drain(ctx)
}

// Close closes the clients to the business nodes and rejects new RPCs to them.
func (l *NodeLinker) Close() error {
	return l.CloseContext(context.Background())
}

// CloseContext closes clients unconditionally and limits the wait for watchers
// to the component's remaining shutdown budget.
func (l *NodeLinker) CloseContext(ctx context.Context) error {
	l.watches.cancel()
	err := l.builder.Close()
	if watchErr := l.watches.waitContext(ctx); err == nil {
		err = watchErr
	}
	return err
}

// shard returns the source cache shard that owns uid.
func (l *NodeLinker) shard(uid int64) *sourceShard {
	return &l.shards[uint64(uid)&(sourceShardNum-1)]
}

// HasNode reports whether the node identified by nid exists.
func (l *NodeLinker) HasNode(nid string) bool {
	_, err := l.dispatcher.FindEndpoint(nid)
	return err == nil
}

// AskNode reports whether the user is located on the node with the given name and instance ID
// nid.
func (l *NodeLinker) AskNode(ctx context.Context, uid int64, name, nid string) (string, bool, error) {
	current, err := l.LocateNode(ctx, uid, name)
	return current, err == nil && current == nid, err
}

// LocateNode returns the node where the user is located.
func (l *NodeLinker) LocateNode(ctx context.Context, uid int64, name string) (string, error) {
	if l.opts.Locator == nil {
		return "", errors.ErrNotFoundLocator
	}
	if nid, ok := l.doLoadSource(uid, name); ok {
		return nid, nil
	}
	key := nodeKey{uid: uid, name: name}
	for range 2 {
		nid, retry, err := l.lookupNode(ctx, key)
		if err != nil {
			return "", err
		}
		if !retry {
			if nid == "" {
				return "", errors.ErrNotFoundUserLocation
			}
			return nid, nil
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	return "", errors.ErrNotFoundUserLocation
}

// wait observes the caller's own cancellation even if it races with completion.
func (read *nodeRead) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-read.done:
		if err := ctx.Err(); err != nil {
			return err
		}
		return read.err
	}
}

// finishReadLocked detaches the current lookup. On success or invalidation,
// waiters recheck the cache instead of trusting a possibly displaced result.
func (sh *sourceShard) finishReadLocked(key nodeKey, err error) {
	if read := sh.reads[key]; read != nil {
		delete(sh.reads, key)
		if read.done != nil {
			read.err = err
			close(read.done)
		}
	}
}

func (l *NodeLinker) lookupNode(ctx context.Context, key nodeKey) (string, bool, error) {
	sh := l.shard(key.uid)
	sh.rw.Lock()
	if nid, ok := sh.sources[key.name][key.uid]; ok {
		sh.rw.Unlock()
		return nid, false, nil
	}
	if read := sh.reads[key]; read != nil {
		if read.done == nil {
			read.done = make(chan struct{})
		}
		sh.rw.Unlock()
		if err := read.wait(ctx); err != nil {
			return "", false, err
		}
		nid, ok := l.doLoadSource(key.uid, key.name)
		return nid, !ok, nil
	}
	read := &nodeRead{}
	sh.reads[key] = read
	sh.rw.Unlock()

	var (
		nid, err = l.queryNode(ctx, sh, key, read)
		canceled = err != nil && ctx.Err() != nil
	)
	sh.rw.Lock()
	defer sh.rw.Unlock()
	if sh.reads[key] != read {
		// A newer binding or reset supersedes an obsolete hit or miss.
		nid = sh.sources[key.name][key.uid]
		if errors.Is(err, errors.ErrNotFoundUserLocation) {
			err = nil
		}
		return nid, nid == "", err
	}

	// Only the instance named by a conditional unbind is stale.
	if _, removed := read.removed[nid]; removed && err == nil {
		sh.finishReadLocked(key, nil)
		return "", true, nil
	}
	if err == nil && nid != "" {
		l.setSourceLocked(sh, key, nid)
		return nid, false, nil
	}
	if err == nil {
		err = errors.ErrNotFoundUserLocation
	}
	if canceled {
		// Another caller may retry. Cancellation cannot confirm a lost local wait.
		sh.finishReadLocked(key, nil)
		return "", false, err
	}
	sh.finishReadLocked(key, err)
	if errors.Is(err, errors.ErrNotFoundUserLocation) {
		if _, held := sh.held[key]; held {
			l.deleteSourceLocked(sh, key, l.opts.ID)
		}
	}
	return "", false, err
}

// A locator is supplied by the application. If it panics or exits the
// goroutine, release its waiters without disturbing a newer lookup.
func (l *NodeLinker) queryNode(ctx context.Context, sh *sourceShard, key nodeKey, read *nodeRead) (string, error) {
	returned := false
	defer func() {
		if !returned {
			sh.rw.Lock()
			if sh.reads[key] == read {
				sh.finishReadLocked(key, nil)
			}
			sh.rw.Unlock()
		}
	}()
	nid, err := l.opts.Locator.LocateNode(ctx, key.uid, key.name)
	returned = true
	return nid, err
}

// LocateNodes returns the list of nodes where the user is located.
func (l *NodeLinker) LocateNodes(ctx context.Context, uid int64) (map[string]string, error) {
	if l.opts.Locator == nil {
		return nil, errors.ErrNotFoundLocator
	}

	return l.opts.Locator.LocateNodes(ctx, uid)
}

// BindNode binds the user to the node with the given name and instance ID nid.
//
// A user may be bound to multiple node servers, but only one server per name. Binding to a server
// with the same name again overwrites the previous binding. The binding is propagated to the gate
// servers and other related node servers through publish-subscribe.
func (l *NodeLinker) BindNode(ctx context.Context, uid int64, name, nid string) error {
	return l.changeNode(ctx, nodeKey{uid: uid, name: name}, nid, locate.BindNode)
}

// UnbindNode removes the binding only if the instance ID still matches.
func (l *NodeLinker) UnbindNode(ctx context.Context, uid int64, name, nid string) error {
	return l.changeNode(ctx, nodeKey{uid: uid, name: name}, nid, locate.UnbindNode)
}

func (l *NodeLinker) changeNode(ctx context.Context, key nodeKey, nid string, op locate.EventType) error {
	if l.opts.Locator == nil {
		return errors.ErrNotFoundLocator
	}
	var (
		err    error
		change *nodeChange
		sh     = l.shard(key.uid)
	)
	sh.rw.Lock()
	change = sh.changes[key]
	if change == nil {
		change = &nodeChange{nid: nid}
		sh.changes[key] = change
	} else {
		change.contested = true
	}
	change.active++
	sh.rw.Unlock()

	if op == locate.BindNode {
		err = l.opts.Locator.BindNode(ctx, key.uid, key.name, nid)
	} else {
		err = l.opts.Locator.UnbindNode(ctx, key.uid, key.name, nid)
	}

	sh.rw.Lock()
	change.active--
	if sh.changes[key] != change {
		sh.rw.Unlock()
		return err
	}
	// A successful local bind must keep the node alive even when another
	// write is pending or the final ownership check is temporarily unavailable.
	if change.contested && op == locate.BindNode && err == nil && nid == l.opts.ID && l.opts.WaitHandler != nil {
		l.evictLocked(sh, key)
		if _, held := sh.held[key]; !held && l.opts.WaitHandler() {
			sh.held[key] = struct{}{}
		}
	}
	if change.active > 0 {
		sh.rw.Unlock()
		return err
	}
	delete(sh.changes, key)
	if change.contested {
		// Completion order does not establish write order. Even a failed
		// last writer can mask a successful earlier bind.
		l.evictLocked(sh, key)
		sh.rw.Unlock()
		if _, readErr := l.LocateNode(ctx, key.uid, key.name); readErr != nil {
			sh.rw.RLock()
			_, held := sh.held[key]
			sh.rw.RUnlock()
			if held {
				l.scheduleChecks()
			}
		}
		return err
	}
	if err == nil {
		if op == locate.BindNode {
			l.setSourceLocked(sh, key, nid)
		} else {
			l.deleteSourceLocked(sh, key, nid)
		}
	}
	sh.rw.Unlock()
	return err
}

// FetchNodeList returns the node services, optionally filtered by states.
func (l *NodeLinker) FetchNodeList(ctx context.Context, states ...cluster.State) ([]*registry.ServiceInstance, error) {
	services, err := l.opts.Registry.Services(ctx, cluster.Node.String())
	if err != nil {
		return nil, err
	}

	if len(states) == 0 {
		return services, nil
	}

	mp := make(map[string]struct{}, len(states))
	for _, state := range states {
		mp[state.String()] = struct{}{}
	}

	list := make([]*registry.ServiceInstance, 0, len(services))
	for i := range services {
		if _, ok := mp[services[i].State]; ok {
			list = append(list, services[i])
		}
	}

	return list, nil
}

// Deliver delivers a message to a node for handling.
func (l *NodeLinker) Deliver(ctx context.Context, args *DeliverArgs) error {
	var (
		err       error
		buf       buffer.Buffer
		isDeliver bool
	)

	switch b := args.Buffer.(type) {
	case []byte:
		buf = buffer.NewBytes(b)
	case buffer.Buffer:
		buf = b
	case *Message:
		if buf, err = l.PackMessage(b, false); err != nil {
			return err
		}
	default:
		return errors.ErrInvalidMessage
	}

	if args.NID != "" {
		client, err := l.doBuildClient(args.NID)
		if err != nil {
			buf.Release()
			return err
		} else {
			return client.Deliver(ctx, args.CID, args.UID, buf)
		}
	} else {
		if _, err = l.doRPC(ctx, args.Route, args.UID, func(ctx context.Context, client *node.Client) (bool, any, error) {
			isDeliver = true

			return false, nil, client.Deliver(ctx, args.CID, args.UID, buf)
		}); err != nil {
			if !isDeliver {
				buf.Release()
			}

			if !errors.Is(err, errors.ErrNotFoundUserLocation) {
				return err
			}
		}

		return nil
	}
}

// Trigger waits for all subscribed nodes. A single subscriber needs no
// goroutine. Multiple nodes are contacted concurrently to isolate slow writes.
// Individual failures are logged and do not change the result.
func (l *NodeLinker) Trigger(ctx context.Context, args *TriggerArgs) error {
	event, err := l.dispatcher.FindEvent(int(args.Event))
	if err != nil {
		return err
	}
	if id, ep, ok := event.SingleEndpoint(); ok {
		l.triggerNode(ctx, args, id, ep)
		return nil
	}
	// Let the caller handle one endpoint after starting all other sends.
	// Only the fan-out needs a shared copy of the caller's arguments.
	var (
		wg       sync.WaitGroup
		first    *endpoint.Endpoint
		firstID  string
		snapshot = *args
	)
	event.VisitEndpoints(func(id string, ep *endpoint.Endpoint) bool {
		if first == nil {
			first, firstID = ep, id
			return true
		}
		wg.Go(func() { l.triggerNode(ctx, &snapshot, id, ep) })
		return true
	})
	if first != nil {
		l.triggerNode(ctx, &snapshot, firstID, first)
	}
	wg.Wait()
	return nil
}

func (l *NodeLinker) triggerNode(ctx context.Context, args *TriggerArgs, insID string, ep *endpoint.Endpoint) {
	client, err := l.builder.Build(ep.Address())
	if err != nil {
		log.Warnf("build node client failed, nid: %s, addr: %s, event: %v, cid: %d, uid: %d, err: %v", insID, ep.Address(), args.Event, args.CID, args.UID, err)
		return
	}
	if err = client.Trigger(ctx, args.Event, args.CID, args.UID); err != nil {
		log.Warnf("trigger event failed, nid: %s, event: %v, cid: %d, uid: %d, err: %v", insID, args.Event, args.CID, args.UID, err)
	}
}

// GetState returns the state of the node identified by nid.
func (l *NodeLinker) GetState(ctx context.Context, nid string) (cluster.State, error) {
	client, err := l.doBuildClient(nid)
	if err != nil {
		return cluster.Shut, err
	}

	return client.GetState(ctx)
}

// SetState sets the state of the node identified by nid.
func (l *NodeLinker) SetState(ctx context.Context, nid string, state cluster.State) error {
	client, err := l.doBuildClient(nid)
	if err != nil {
		return err
	}

	return client.SetState(ctx, state)
}

// doRPC performs an RPC call against a node selected by the given route.
func (l *NodeLinker) doRPC(ctx context.Context, routeID int32, uid int64, fn func(ctx context.Context, client *node.Client) (bool, any, error)) (any, error) {
	var (
		err       error
		nid       string
		prev      string
		route     *dispatcher.Route
		client    *node.Client
		ep        *endpoint.Endpoint
		continued bool
		reply     any
	)

	if route, err = l.dispatcher.FindRoute(routeID); err != nil {
		return nil, err
	}

	if uid == 0 && (route.Stateful() || route.Authorized()) {
		return nil, errors.ErrIllegalRequest
	}

	if l.opts.Kind == cluster.Gate && route.Internal() {
		return nil, errors.ErrIllegalRequest
	}

	for attempt := range 2 {
		if route.Stateful() {
			current, locateErr := l.LocateNode(ctx, uid, route.Group())
			if locateErr != nil {
				return nil, locateErr
			}

			nid = current
			if nid == prev {
				return reply, err
			}
		}

		if ep, err = route.FindEndpoint(nid); err != nil {
			if !route.Stateful() || !errors.Is(err, errors.ErrNotFoundEndpoint) {
				return nil, err
			}
			// No frame was sent. Invalidate only the missing instance and
			// allow one relocation, including a fresh dispatcher snapshot.
			l.evictRoute(uid, route.Group(), nid)
			if attempt != 0 {
				return nil, err
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			next, routeErr := l.dispatcher.FindRoute(routeID)
			if routeErr != nil {
				return nil, routeErr
			}
			if !next.Stateful() || next.Group() != route.Group() ||
				(l.opts.Kind == cluster.Gate && next.Internal()) {
				return nil, err
			}
			route = next
			continue
		}
		prev = nid

		if client, err = l.builder.Build(ep.Address()); err != nil {
			return nil, err
		}

		if continued, reply, err = fn(ctx, client); continued {
			if route.Stateful() {
				l.doDeleteSource(uid, route.Group(), prev)
			}
			continue
		}

		break
	}

	return reply, err
}

// doBuildClient builds a node client for the given instance ID.
func (l *NodeLinker) doBuildClient(nid string) (*node.Client, error) {
	if nid == "" {
		return nil, errors.ErrInvalidNID
	}

	ep, err := l.dispatcher.FindEndpoint(nid)
	if err != nil {
		return nil, err
	}

	return l.builder.Build(ep.Address())
}

// PackMessage packs a message into a buffer, optionally encrypting its payload.
func (l *NodeLinker) PackMessage(message *Message, encrypt bool) (buffer.Buffer, error) {
	headroom := packet.MessageBufferHeadroom()
	if headroom > 0 {
		// Packers without in-place support keep the original Marshal path.
		headroom += node.DeliverReqHeadroom()
	}
	return packMessage(&l.encoder, l.opts.Codec, l.opts.Encryptor, message, encrypt, headroom)
}

// doPackBuffer encodes message, encrypting the encoded bytes when encrypt is true.
func (l *NodeLinker) doPackBuffer(message any, encrypt bool) ([]byte, error) {
	return packBuffer(l.opts.Codec, l.opts.Encryptor, message, encrypt)
}

// A bind notification supersedes pending writes even when the ID is unchanged.
func (l *NodeLinker) doStoreSource(uid int64, name, nid string) {
	var (
		sh  = l.shard(uid)
		key = nodeKey{uid: uid, name: name}
	)
	sh.rw.Lock()
	delete(sh.changes, key)
	l.setSourceLocked(sh, key, nid)
	sh.rw.Unlock()
}

// The Node counter hooks are synchronous and must not reenter the linker.
// Run them under the shard lock so a removal cannot overtake its registration.
func (l *NodeLinker) setSourceLocked(sh *sourceShard, key nodeKey, nid string) {
	sh.finishReadLocked(key, nil)
	sources := sh.sources[key.name]
	old, exists := sources[key.uid]
	if _, held := sh.held[key]; held {
		delete(sh.held, key)
		old, exists = l.opts.ID, true
	}
	if sources == nil {
		sources = make(map[int64]string)
		sh.sources[key.name] = sources
	}
	sources[key.uid] = nid
	if exists && old == nid {
		return
	}
	if nid == l.opts.ID && l.opts.WaitHandler != nil {
		l.opts.WaitHandler()
	}
	if exists && old == l.opts.ID && l.opts.DoneHandler != nil {
		l.opts.DoneHandler()
	}
}

func (l *NodeLinker) doDeleteSource(uid int64, name, nid string) {
	var (
		sh  = l.shard(uid)
		key = nodeKey{uid: uid, name: name}
	)
	sh.rw.Lock()
	if change := sh.changes[key]; change != nil && !change.contested && change.nid == nid {
		delete(sh.changes, key)
	}
	l.deleteSourceLocked(sh, key, nid)
	sh.rw.Unlock()
}

func (l *NodeLinker) deleteSourceLocked(sh *sourceShard, key nodeKey, nid string) {
	if read := sh.reads[key]; read != nil {
		if read.removed == nil {
			read.removed = make(map[string]struct{})
		}
		read.removed[nid] = struct{}{}
	}
	sources := sh.sources[key.name]
	if _, held := sh.held[key]; held && nid == l.opts.ID {
		delete(sh.held, key)
	} else {
		if current, ok := sources[key.uid]; !ok || current != nid {
			return
		}
		delete(sources, key.uid)
		if len(sources) == 0 {
			delete(sh.sources, key.name)
		}
	}
	if nid == l.opts.ID && l.opts.DoneHandler != nil {
		l.opts.DoneHandler()
	}
}

// doLoadSource loads the node source of the user.
//
// It is called for every stateful message delivery. It takes the read lock on the shard selected
// by UID, avoiding the cache-line contention a global lock would cause under high-concurrency
// delivery.
func (l *NodeLinker) doLoadSource(uid int64, name string) (string, bool) {
	sh := l.shard(uid)

	sh.rw.RLock()
	nid, ok := sh.sources[name][uid]
	sh.rw.RUnlock()
	return nid, ok
}

// WatchUserLocate watches user locate events and keeps the local source cache in sync.
func (l *NodeLinker) WatchUserLocate() {
	if l.opts.Locator == nil {
		return
	}

	startWatch(l.watches, func(ctx context.Context) (locate.Watcher, error) {
		w, err := l.opts.Locator.Watch(ctx, cluster.Node.String())
		if err != nil {
			return nil, err
		}
		return locationWatch{Watcher: w, reset: l.resetLocations}, nil
	}, func(events []*locate.Event) {
		for _, event := range events {
			switch event.Type {
			case locate.BindNode:
				l.doStoreSource(event.UID, event.InsName, event.InsID)
			case locate.UnbindNode:
				l.doDeleteSource(event.UID, event.InsName, event.InsID)
			default:
				// ignore
			}
		}
	})
}

// WatchClusterInstance watches cluster instance changes and refreshes the dispatcher.
func (l *NodeLinker) WatchClusterInstance() {
	startWatch(l.watches, func(ctx context.Context) (registry.Watcher, error) {
		return l.opts.Registry.Watch(ctx, cluster.Node.String())
	}, func(services []*registry.ServiceInstance) {
		l.dispatcher.ReplaceServices(services...)
		l.builder.UpdateEndpoints(l.dispatcher.Endpoints())
	})
}
