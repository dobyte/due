package link

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/dispatcher"
	"github.com/dobyte/due/v2/internal/packetbuf"
	"github.com/dobyte/due/v2/internal/transporter/gate"
	"github.com/dobyte/due/v2/locate"
	"github.com/dobyte/due/v2/packet"
	"github.com/dobyte/due/v2/registry"
	"golang.org/x/sync/errgroup"
)

const gateRPCAttempts = 2

// Limit scheduling per batch on the fire-and-forget path. ACK calls can
// spend most of their lifetime waiting for a remote response.
const maxNoAckWorkers = 16

type GateLinker struct {
	encoder    packetbuf.Encoder
	watches    *watchGroup // Watch lifetime
	opts       *Options    // Options
	bindMu     sync.Mutex
	binding    map[int64]*gateBind
	sources    sync.Map               // UID -> GID or *gateLookup during a cache miss
	builder    *gate.Builder          // Builder
	dispatcher *dispatcher.Dispatcher // Dispatcher
}

func NewGateLinker(ctx context.Context, opts *Options) *GateLinker {
	l := &GateLinker{
		watches:    newWatchGroup(ctx),
		opts:       opts,
		binding:    make(map[int64]*gateBind),
		dispatcher: dispatcher.NewDispatcher(opts.Dispatch),
		builder: gate.NewBuilder(&gate.ClientOptions{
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

	return l
}

// Close closes the clients to the gateways and rejects new RPCs to them.
func (l *GateLinker) Close() error {
	l.watches.cancel()
	err := l.builder.Close()
	if watchErr := l.watches.wait(); err == nil {
		err = watchErr
	}
	return err
}

// HasGate reports whether the gate identified by gid exists.
func (l *GateLinker) HasGate(gid string) bool {
	_, err := l.dispatcher.FindEndpoint(gid)
	return err == nil
}

// AskGate reports whether the user is located on the gate identified by gid.
func (l *GateLinker) AskGate(ctx context.Context, gid string, uid int64) (string, bool, error) {
	insID, err := l.LocateGate(ctx, uid)
	if err != nil {
		return "", false, err
	}

	return insID, insID == gid, nil
}

// A lookup can publish only while its own marker is still in the cache.
// A bind replaces the marker. A conditional unbind invalidates only its own GID.
type gateLookup struct {
	reset   bool                // Released by a subscription gap, not an unbind.
	removed map[string]struct{} // conditional unbinds, guarded by bindMu
	done    chan struct{}
	err     error // Published by closing done, never retained in the cache.
}

// The first conditional unbind wakes waiters without discarding a
// possible result for a different gate. A waiter may take over the lookup.
// All completions and unbind notifications are serialized by bindMu.
func (g *gateLookup) finish(err error) {
	if g.removed == nil {
		g.err = err
		close(g.done)
	}
}

// LocateGate returns the gate where the user is located.
func (l *GateLinker) LocateGate(ctx context.Context, uid int64) (string, error) {
	if l.opts.Locator == nil {
		return "", errors.ErrNotFoundLocator
	}
	retried := false
	for {
		if value, ok := l.sources.Load(uid); ok {
			switch current := value.(type) {
			case string:
				if current != "" {
					return current, nil
				}
				l.sources.CompareAndDelete(uid, "")
			case *gateLookup:
				select {
				case <-current.done:
					if err := ctx.Err(); err != nil {
						return "", err
					}
					if current.err != nil {
						return "", current.err
					}
					// Only a conditional unbind can leave a completed marker.
					l.sources.CompareAndDelete(uid, current)
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			continue
		}
		lookup := &gateLookup{done: make(chan struct{})}
		if _, loaded := l.sources.LoadOrStore(uid, lookup); loaded {
			continue
		}
		gid, err := l.opts.Locator.LocateGate(ctx, uid)
		l.bindMu.Lock()
		_, removed := lookup.removed[gid]
		if err == nil && gid != "" && !removed && l.sources.CompareAndSwap(uid, lookup, gid) {
			lookup.finish(nil)
			l.bindMu.Unlock()
			return gid, nil
		}
		if l.sources.CompareAndDelete(uid, lookup) {
			if err == nil {
				err = errors.ErrNotFoundUserLocation
			}
			if ctx.Err() == nil {
				lookup.finish(err)
			} else {
				lookup.finish(nil)
			}
			l.bindMu.Unlock()
			return "", err
		}
		// A reset or a waiter taking over after an unrelated unbind
		// requires a fresh lookup. Never publish a displaced result.
		retry := lookup.reset || (lookup.removed != nil && !removed && err == nil && gid != "")
		l.bindMu.Unlock()
		if retry && !retried && ctx.Err() == nil {
			retried = true
			continue
		}
		if err != nil && !errors.Is(err, errors.ErrNotFoundUserLocation) {
			return "", err
		}
		if value, ok := l.sources.Load(uid); ok {
			if current, ok := value.(string); ok && current != "" {
				return current, nil
			}
		}
		return "", errors.ErrNotFoundUserLocation
	}
}

// A token exists only while a bind can still publish its response.
type gateBind struct {
	gid string
}

func (l *GateLinker) rememberGate(uid int64, gid string) {
	l.bindMu.Lock()
	delete(l.binding, uid)
	l.publishGate(uid, gid)
	l.bindMu.Unlock()
}

// The goroutine that replaces or removes the marker wakes all waiters,
// even if the locator has not yet returned.
func (l *GateLinker) publishGate(uid int64, gid string) {
	previous, _ := l.sources.Swap(uid, gid)
	if lookup, ok := previous.(*gateLookup); ok {
		lookup.finish(nil)
	}
}

func (l *GateLinker) forgetGate(uid int64, gid string) {
	l.bindMu.Lock()
	defer l.bindMu.Unlock()
	if pending := l.binding[uid]; pending != nil && (gid == "" || gid == pending.gid) {
		delete(l.binding, uid)
	}
	for {
		value, ok := l.sources.Load(uid)
		if !ok {
			return
		}
		if current, known := value.(string); known && gid != "" && current != gid {
			return
		}
		if lookup, ok := value.(*gateLookup); ok && gid != "" {
			if lookup.removed == nil {
				lookup.removed = make(map[string]struct{})
				close(lookup.done)
			}
			lookup.removed[gid] = struct{}{}
			return
		}
		if l.sources.CompareAndDelete(uid, value) {
			if lookup, ok := value.(*gateLookup); ok {
				lookup.finish(nil)
			}
			return
		}
		// The lookup may have published its result since Load. Check the GID again.
	}
}

// BindGate binds the connection cid and user uid to the gate identified by gid.
func (l *GateLinker) BindGate(ctx context.Context, gid string, cid, uid int64) error {
	client, err := l.doBuildClient(gid)
	if err != nil {
		return err
	}

	pending := &gateBind{gid: gid}
	l.bindMu.Lock()
	l.binding[uid] = pending
	l.bindMu.Unlock()

	err = client.Bind(ctx, cid, uid)
	l.bindMu.Lock()
	if l.binding[uid] == pending {
		delete(l.binding, uid)
		if err == nil {
			l.publishGate(uid, gid)
		}
	}
	l.bindMu.Unlock()
	return err
}

// UnbindGate unbinds the user from its gate.
func (l *GateLinker) UnbindGate(ctx context.Context, uid int64) error {
	_, err := l.doRPC(ctx, uid, func(gid string, client *gate.Client, index, total int) (bool, any, error) {
		err := client.Unbind(ctx, uid)
		if err == nil {
			l.forgetGate(uid, gid)
		}
		return sessionResult(index, total, nil, err)
	})
	return err
}

// FetchGateList returns the gate services, optionally filtered by states.
func (l *GateLinker) FetchGateList(ctx context.Context, states ...cluster.State) ([]*registry.ServiceInstance, error) {
	services, err := l.opts.Registry.Services(ctx, cluster.Gate.String())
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

// GetState returns the state of the gate identified by gid.
func (l *GateLinker) GetState(ctx context.Context, gid string) (cluster.State, error) {
	client, err := l.doBuildClient(gid)
	if err != nil {
		return cluster.Shut, err
	}

	return client.GetState(ctx)
}

// SetState sets the state of the gate identified by gid.
func (l *GateLinker) SetState(ctx context.Context, gid string, state cluster.State) error {
	client, err := l.doBuildClient(gid)
	if err != nil {
		return err
	}

	return client.SetState(ctx, state)
}

// GetIP returns the client IP for the given session target.
func (l *GateLinker) GetIP(ctx context.Context, args *GetIPArgs) (string, error) {
	switch args.Kind {
	case cluster.Conn:
		return l.doDirectGetIP(ctx, args.GID, args.Kind, args.Target)
	case cluster.User:
		if args.GID == "" {
			return l.doIndirectGetIP(ctx, args.Target)
		} else {
			return l.doDirectGetIP(ctx, args.GID, args.Kind, args.Target)
		}
	default:
		return "", errors.ErrInvalidSessionKind
	}
}

// doDirectGetIP gets the IP directly from the gate identified by gid.
func (l *GateLinker) doDirectGetIP(ctx context.Context, gid string, kind cluster.Session, target int64) (string, error) {
	client, err := l.doBuildClient(gid)
	if err != nil {
		return "", err
	}

	return client.GetIP(ctx, kind, target)
}

// doIndirectGetIP locates the user's gate and gets the IP from it.
func (l *GateLinker) doIndirectGetIP(ctx context.Context, uid int64) (string, error) {
	// doRPC invokes each attempt in sequence. Keep the last IP out of the interface result.
	var ip string
	_, err := l.doRPC(ctx, uid, func(_ string, client *gate.Client, index, total int) (bool, any, error) {
		var callErr error
		ip, callErr = client.GetIP(ctx, cluster.User, uid)
		return sessionResult(index, total, nil, callErr)
	})
	if err != nil {
		return "", err
	}

	return ip, nil
}

// Stat returns the total number of sessions of the given kind across all gates.
func (l *GateLinker) Stat(ctx context.Context, kind cluster.Session) (int64, error) {
	endpoints := l.dispatcher.Endpoints()
	switch len(endpoints) {
	case 0:
		return 0, nil
	case 1:
		for _, ep := range endpoints {
			return l.statGate(ctx, ep.Address(), kind)
		}
	}
	var (
		total           atomic.Int64
		group, groupCtx = errgroup.WithContext(ctx)
	)
	for _, ep := range endpoints {
		group.Go(func() error {
			n, err := l.statGate(groupCtx, ep.Address(), kind)
			if err == nil {
				total.Add(n)
			}
			return err
		})
	}
	var (
		err = group.Wait()
		n   = total.Load()
	)
	if n > 0 {
		return n, nil
	}
	return n, err
}

func (l *GateLinker) statGate(ctx context.Context, addr string, kind cluster.Session) (int64, error) {
	client, err := l.builder.Build(addr)
	if err != nil {
		return 0, err
	}
	return client.Stat(ctx, kind)
}

// IsOnline reports whether the session target is online.
func (l *GateLinker) IsOnline(ctx context.Context, args *IsOnlineArgs) (bool, error) {
	switch args.Kind {
	case cluster.Conn:
		return l.doDirectIsOnline(ctx, args)
	case cluster.User:
		if args.GID == "" {
			return l.doIndirectIsOnline(ctx, args)
		} else {
			return l.doDirectIsOnline(ctx, args)
		}
	default:
		return false, errors.ErrInvalidSessionKind
	}
}

// doDirectIsOnline checks whether the target is online directly on its gate.
func (l *GateLinker) doDirectIsOnline(ctx context.Context, args *IsOnlineArgs) (bool, error) {
	client, err := l.doBuildClient(args.GID)
	if err != nil {
		return false, err
	}

	return client.IsOnline(ctx, args.Kind, args.Target)
}

// doIndirectIsOnline locates the user's gate and checks whether the user is online there.
func (l *GateLinker) doIndirectIsOnline(ctx context.Context, args *IsOnlineArgs) (bool, error) {
	var offline bool
	v, err := l.doRPC(ctx, args.Target, func(_ string, client *gate.Client, index, total int) (bool, any, error) {
		isOnline, err := client.IsOnline(ctx, args.Kind, args.Target)
		if err == nil && !isOnline && index < total {
			offline = true
			return true, false, nil
		}
		return sessionResult(index, total, isOnline, err)
	})
	if offline && errors.Is(err, errors.ErrNotFoundUserLocation) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return v.(bool), nil
}

// Disconnect disconnects the session target.
func (l *GateLinker) Disconnect(ctx context.Context, args *DisconnectArgs) error {
	switch args.Kind {
	case cluster.Conn:
		return l.doDirectDisconnect(ctx, args)
	case cluster.User:
		if args.GID == "" {
			return l.doIndirectDisconnect(ctx, args.Target, args.Force)
		} else {
			return l.doDirectDisconnect(ctx, args)
		}
	default:
		return errors.ErrInvalidSessionKind
	}
}

// doDirectDisconnect disconnects the session directly on its gate.
func (l *GateLinker) doDirectDisconnect(ctx context.Context, args *DisconnectArgs) error {
	client, err := l.doBuildClient(args.GID)
	if err != nil {
		return err
	}

	return client.Disconnect(ctx, args.Kind, args.Target, args.Force)
}

// doIndirectDisconnect locates the user's gate and disconnects the user there.
func (l *GateLinker) doIndirectDisconnect(ctx context.Context, uid int64, force bool) error {
	_, err := l.doRPC(ctx, uid, func(_ string, client *gate.Client, index, total int) (bool, any, error) {
		return sessionResult(index, total, nil, client.Disconnect(ctx, cluster.User, uid, force))
	})

	return err
}

// Push pushes a message to a single target.
func (l *GateLinker) Push(ctx context.Context, args *PushArgs) error {
	switch args.Kind {
	case cluster.Conn:
		return l.doDirectPush(ctx, args.Kind, args.GID, args.Target, args.Disconnect, args.Message, args.Ack)
	case cluster.User:
		if args.GID != "" {
			return l.doDirectPush(ctx, args.Kind, args.GID, args.Target, args.Disconnect, args.Message, args.Ack)
		}

		return l.doIndirectPush(ctx, args.Kind, args.Target, args.Disconnect, args.Message, args.Ack)
	default:
		return errors.ErrInvalidSessionKind
	}
}

// doDirectPush pushes a message to a target on a known gate.
func (l *GateLinker) doDirectPush(ctx context.Context, kind cluster.Session, gid string, target int64, disconnect bool, message *Message, ack bool) error {
	client, err := l.doBuildClient(gid)
	if err != nil {
		return err
	}

	buf, err := l.PackMessage(message, true)
	if err != nil {
		return err
	}

	return client.Push(ctx, kind, target, disconnect, buf, ack)
}

// doIndirectPush locates the user's gate and pushes the message there.
func (l *GateLinker) doIndirectPush(ctx context.Context, kind cluster.Session, target int64, disconnect bool, message *Message, ack bool) error {
	buf, err := l.PackMessage(message, true)
	if err != nil {
		return err
	}

	if ack {
		// Reserve one release for each possible transport attempt.
		buf.Delay(gateRPCAttempts)
	}

	return l.doPush(ctx, kind, target, disconnect, buf, ack)
}

// doPush pushes a message to a single target through the gate that owns it.
func (l *GateLinker) doPush(ctx context.Context, kind cluster.Session, target int64, disconnect bool, message buffer.Buffer, ack bool) error {
	// Only an actual Push transfers a release to the transport. Re-locating
	// a missing endpoint consumes an attempt but leaves the payload intact.
	remaining := 1
	if ack {
		remaining = gateRPCAttempts
	}
	_, err := l.doRPC(ctx, target, func(_ string, client *gate.Client, _, _ int) (bool, any, error) {
		remaining--
		err := client.Push(ctx, kind, target, disconnect, message, ack)
		return ack && errors.Is(err, errors.ErrNotFoundSession), nil, err
	})
	for range remaining {
		message.Release()
	}

	return err
}

// Multicast pushes a message to multiple targets.
//
// Set args.Ack to true to obtain the number of targets the message was pushed to successfully.
func (l *GateLinker) Multicast(ctx context.Context, args *MulticastArgs) (int64, error) {
	switch args.Kind {
	case cluster.Conn:
		return l.doDirectMulticast(ctx, args)
	case cluster.User:
		if args.GID == "" {
			return l.doIndirectMulticast(ctx, args)
		} else {
			return l.doDirectMulticast(ctx, args)
		}
	default:
		return 0, errors.ErrInvalidSessionKind
	}
}

// doDirectMulticast pushes a message to multiple targets on the same gate server.
func (l *GateLinker) doDirectMulticast(ctx context.Context, args *MulticastArgs) (int64, error) {
	n := len(args.Targets)

	if n == 0 {
		return 0, errors.ErrReceiveTargetEmpty
	}

	client, err := l.doBuildClient(args.GID)
	if err != nil {
		return 0, err
	}

	message, err := l.PackMessage(args.Message, true)
	if err != nil {
		return 0, err
	}

	if n == 1 {
		if err := client.Push(ctx, args.Kind, args.Targets[0], args.Disconnect, message, args.Ack); err != nil {
			return 0, err
		} else {
			if args.Ack {
				return 1, nil
			} else {
				return 0, nil
			}
		}
	} else {
		return client.Multicast(ctx, args.Kind, args.Targets, args.Disconnect, message, args.Ack)
	}
}

// doIndirectMulticast pushes a message to multiple targets by locating each target's gate.
func (l *GateLinker) doIndirectMulticast(ctx context.Context, args *MulticastArgs) (int64, error) {
	n := len(args.Targets)

	if n == 0 {
		return 0, errors.ErrReceiveTargetEmpty
	}

	message, err := l.PackMessage(args.Message, true)
	if err != nil {
		return 0, err
	}

	if args.Ack {
		message.Delay(n * gateRPCAttempts)

		if n == 1 {
			if err := l.doPush(ctx, args.Kind, args.Targets[0], args.Disconnect, message, args.Ack); err != nil {
				return 0, err
			} else {
				return 1, nil
			}
		} else {
			return l.doMulticast(ctx, args.Kind, args.Targets, args.Disconnect, message, args.Ack)
		}
	} else {
		if n == 1 {
			return 0, l.doPush(ctx, args.Kind, args.Targets[0], args.Disconnect, message, args.Ack)
		} else {
			message.Delay(n)

			if _, err := l.doMulticast(ctx, args.Kind, args.Targets, args.Disconnect, message, args.Ack); err != nil {
				return 0, err
			} else {
				return 0, nil
			}
		}
	}
}

// doMulticast pushes a message to each target concurrently and reports how many succeeded.
func (l *GateLinker) doMulticast(ctx context.Context, kind cluster.Session, targets []int64, disconnect bool, message buffer.Buffer, ack bool) (total int64, err error) {
	// A missing session must not cancel delivery to the other recipients.
	const (
		minGroupedTargets = 128
		cancelGroups      = 8
	)
	type group struct {
		ctx    context.Context
		cancel context.CancelFunc
	}
	var (
		groups  *[cancelGroups]group
		eg      errgroup.Group
		next    atomic.Int64
		bounded = !ack && len(targets) > maxNoAckWorkers
		workers = len(targets)
		push    = func() error {
			var (
				first error
				sent  int64
			)
			for {
				i := next.Add(1) - 1
				if i >= int64(len(targets)) {
					break
				}
				// Every occurrence owns a reference even after cancellation or failure.
				callCtx := ctx
				if groups != nil {
					callCtx = groups[i%cancelGroups].ctx
				}
				if err := l.doPush(callCtx, kind, targets[i], disconnect, message, ack); err != nil {
					if first == nil {
						first = err
					}
				} else {
					sent++
				}
				if !bounded {
					break
				}
			}
			if sent != 0 {
				atomic.AddInt64(&total, sent)
			}
			return first
		}
	)
	if bounded {
		workers = maxNoAckWorkers
	} else if ack && len(targets) >= minGroupedTargets && ctx.Done() != nil {
		// Immediate RPCs wait on the caller's Done channel. Spread large
		// batches across a fixed number of children to reduce contention
		// without limiting concurrent calls or sharing their RPC timeouts.
		groups = new([cancelGroups]group)
		for i := range groups {
			groups[i].ctx, groups[i].cancel = context.WithCancel(ctx)
		}
	}
	for range workers {
		eg.Go(push)
	}

	err = eg.Wait()
	if groups != nil {
		for i := range groups {
			groups[i].cancel()
		}
	}
	if err != nil && total == 0 {
		return 0, err
	} else {
		return total, nil
	}
}

// sendGateFrame shares one immutable frame. Keep the same cancellation and
// per-endpoint ownership as the acknowledged fan-out.
func (l *GateLinker) sendGateFrame(ctx context.Context, endpoints map[string]*endpoint.Endpoint, frame buffer.Buffer) error {
	if len(endpoints) == 1 {
		for _, ep := range endpoints {
			return l.pushGateFrame(ctx, ep.Address(), frame)
		}
	}
	frame.Delay(len(endpoints))
	group, groupCtx := errgroup.WithContext(ctx)
	for _, ep := range endpoints {
		group.Go(func() error { return l.pushGateFrame(groupCtx, ep.Address(), frame) })
	}
	return group.Wait()
}

func (l *GateLinker) pushGateFrame(ctx context.Context, addr string, frame buffer.Buffer) error {
	client, err := l.builder.Build(addr)
	if err != nil {
		frame.Release()
		return err
	}
	return client.PushFrame(ctx, frame)
}

// Broadcast pushes a broadcast message to every gate.
func (l *GateLinker) Broadcast(ctx context.Context, args *BroadcastArgs) (int64, error) {
	var (
		endpoints = l.dispatcher.Endpoints()
		n         = len(endpoints)
	)

	if n == 0 {
		return 0, nil
	}

	message, err := l.PackMessage(args.Message, true)
	if err != nil {
		return 0, err
	}

	if !args.Ack {
		return 0, l.sendGateFrame(ctx, endpoints, gate.BroadcastFrame(args.Kind, args.Disconnect, message))
	}
	if n == 1 {
		for _, ep := range endpoints {
			return l.doBroadcast(ctx, ep.Address(), args.Kind, args.Disconnect, message, args.Ack)
		}

		return 0, nil
	} else {
		var (
			total   int64
			eg, ctx = errgroup.WithContext(ctx)
		)

		message.Delay(n)

		for _, ep := range endpoints {
			addr := ep.Address()

			eg.Go(func() error {
				if v, err := l.doBroadcast(ctx, addr, args.Kind, args.Disconnect, message, args.Ack); err != nil {
					return err
				} else {
					atomic.AddInt64(&total, v)

					return nil
				}
			})
		}

		if err = eg.Wait(); err != nil && total == 0 {
			return 0, err
		} else {
			return total, nil
		}
	}
}

// doBroadcast pushes a broadcast message to the gate at addr.
func (l *GateLinker) doBroadcast(ctx context.Context, addr string, kind cluster.Session, disconnect bool, message buffer.Buffer, ack bool) (int64, error) {
	if client, err := l.builder.Build(addr); err != nil {
		message.Release()

		return 0, err
	} else {
		return client.Broadcast(ctx, kind, disconnect, message, ack)
	}
}

// Publish publishes a channel message to every gate.
func (l *GateLinker) Publish(ctx context.Context, args *PublishArgs) (int64, error) {
	var (
		endpoints = l.dispatcher.Endpoints()
		n         = len(endpoints)
	)

	if n == 0 {
		return 0, nil
	}

	message, err := l.PackMessage(args.Message, true)
	if err != nil {
		return 0, err
	}

	if !args.Ack {
		// For an invalid channel preserve the existing build/validation error order.
		if frame := gate.PublishFrame(args.Channel, args.Disconnect, message); frame != nil {
			return 0, l.sendGateFrame(ctx, endpoints, frame)
		}
	}
	if n == 1 {
		for _, ep := range endpoints {
			return l.doPublish(ctx, ep.Address(), args.Channel, args.Disconnect, message, args.Ack)
		}

		return 0, nil
	} else {
		var (
			total   int64
			eg, ctx = errgroup.WithContext(ctx)
		)

		message.Delay(n)

		for _, ep := range endpoints {
			addr := ep.Address()

			eg.Go(func() error {
				if v, err := l.doPublish(ctx, addr, args.Channel, args.Disconnect, message, args.Ack); err != nil {
					return err
				} else {
					atomic.AddInt64(&total, v)

					return nil
				}
			})
		}

		if err = eg.Wait(); err != nil && total == 0 {
			return 0, err
		} else {
			return total, nil
		}
	}
}

// doPublish publishes a channel message to the gate at addr.
func (l *GateLinker) doPublish(ctx context.Context, addr string, channel string, disconnect bool, message buffer.Buffer, ack bool) (int64, error) {
	if client, err := l.builder.Build(addr); err != nil {
		message.Release()

		return 0, err
	} else {
		return client.Publish(ctx, channel, disconnect, message, ack)
	}
}

// Subscribe subscribes the targets to a channel.
func (l *GateLinker) Subscribe(ctx context.Context, args *SubscribeArgs) error {
	switch args.Kind {
	case cluster.Conn:
		return l.doDirectSubscribe(ctx, args)
	case cluster.User:
		if args.GID == "" {
			return l.doIndirectSubscribe(ctx, args)
		} else {
			return l.doDirectSubscribe(ctx, args)
		}
	default:
		return errors.ErrInvalidSessionKind
	}
}

// doDirectSubscribe subscribes the targets on the same gate server.
func (l *GateLinker) doDirectSubscribe(ctx context.Context, args *SubscribeArgs) error {
	if len(args.Targets) == 0 {
		return errors.ErrReceiveTargetEmpty
	}

	client, err := l.doBuildClient(args.GID)
	if err != nil {
		return err
	}

	return client.Subscribe(ctx, args.Kind, args.Targets, args.Channel)
}

// doIndirectSubscribe subscribes each target on the gate that owns it.
func (l *GateLinker) doIndirectSubscribe(ctx context.Context, args *SubscribeArgs) error {
	return l.doIndirectSubscription(ctx, args.Kind, args.Targets, args.Channel, (*gate.Client).Subscribe)
}

// Unsubscribe unsubscribes the targets from a channel.
func (l *GateLinker) Unsubscribe(ctx context.Context, args *UnsubscribeArgs) error {
	switch args.Kind {
	case cluster.Conn:
		return l.doDirectUnsubscribe(ctx, args)
	case cluster.User:
		if args.GID == "" {
			return l.doIndirectUnsubscribe(ctx, args)
		} else {
			return l.doDirectUnsubscribe(ctx, args)
		}
	default:
		return errors.ErrInvalidSessionKind
	}
}

// doDirectUnsubscribe unsubscribes the targets on the same gate server.
func (l *GateLinker) doDirectUnsubscribe(ctx context.Context, args *UnsubscribeArgs) error {
	if len(args.Targets) == 0 {
		return errors.ErrReceiveTargetEmpty
	}

	client, err := l.doBuildClient(args.GID)
	if err != nil {
		return err
	}

	return client.Unsubscribe(ctx, args.Kind, args.Targets, args.Channel)
}

// doIndirectUnsubscribe unsubscribes each target on the gate that owns it.
func (l *GateLinker) doIndirectUnsubscribe(ctx context.Context, args *UnsubscribeArgs) error {
	return l.doIndirectSubscription(ctx, args.Kind, args.Targets, args.Channel, (*gate.Client).Unsubscribe)
}

// A single target needs the same location and retry logic, without a worker or group context.
func (l *GateLinker) doIndirectSubscription(ctx context.Context, kind cluster.Session, targets []int64, channel string,
	send func(*gate.Client, context.Context, cluster.Session, []int64, string) error,
) error {
	if len(targets) == 0 {
		return errors.ErrReceiveTargetEmpty
	}

	invoke := func(ctx context.Context, target []int64) error {
		_, err := l.doRPC(ctx, target[0], func(_ string, client *gate.Client, _, _ int) (bool, any, error) {
			return false, nil, send(client, ctx, kind, target, channel)
		})
		return err
	}
	if len(targets) == 1 {
		return invoke(ctx, targets)
	}

	// Share one closure across tasks. Each occurrence, including duplicate UIDs,
	// still gets its own lookup and RPC with a capacity-limited target slice.
	var (
		next         atomic.Int64
		eg, groupCtx = errgroup.WithContext(ctx)
		run          = func() error {
			i := next.Add(1) - 1
			return invoke(groupCtx, targets[i:i+1:i+1])
		}
	)
	for range targets {
		eg.Go(run)
	}
	return eg.Wait()
}

// sessionResult preserves the missing-session behavior of queries, unbind and disconnect:
// retry on relocation, otherwise accept the empty result. Push requires an actual ACK.
func sessionResult(index, total int, reply any, err error) (bool, any, error) {
	retry := errors.Is(err, errors.ErrNotFoundSession)
	if retry && index < total {
		return true, reply, nil
	}
	return retry, reply, err
}

// doRPC allows one relocation for a missing endpoint or a missing session.
// Never send twice to the same gate or replay an ambiguous transport failure.
func (l *GateLinker) doRPC(ctx context.Context, uid int64, invoke func(gid string, client *gate.Client, index, total int) (bool, any, error)) (any, error) {
	var (
		err       error
		prev      string
		continued bool
		reply     any
	)

	for i := range gateRPCAttempts {
		gid, locateErr := l.LocateGate(ctx, uid)
		if locateErr != nil {
			return nil, locateErr
		}

		if gid == prev {
			return reply, err
		}

		client, buildErr := l.doBuildClient(gid)
		if buildErr != nil {
			if !errors.Is(buildErr, errors.ErrNotFoundEndpoint) {
				return nil, buildErr
			}
			l.sources.CompareAndDelete(uid, gid)
			if i+1 == gateRPCAttempts {
				return nil, buildErr
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			continue
		}

		prev = gid
		if continued, reply, err = invoke(gid, client, i+1, gateRPCAttempts); !continued {
			break
		}

		l.sources.CompareAndDelete(uid, gid)
	}

	return reply, err
}

// doBuildClient builds a gate client for the given instance ID.
func (l *GateLinker) doBuildClient(gid string) (*gate.Client, error) {
	if gid == "" {
		return nil, errors.ErrInvalidGID
	}

	ep, err := l.dispatcher.FindEndpoint(gid)
	if err != nil {
		return nil, err
	}

	return l.builder.Build(ep.Address())
}

// PackMessage packs a message into a buffer, optionally encrypting its payload.
func (l *GateLinker) PackMessage(message *Message, encrypt bool) (buffer.Buffer, error) {
	headroom := packet.MessageBufferHeadroom() + gate.PushReqHeadroom()
	return packMessage(&l.encoder, l.opts.Codec, l.opts.Encryptor, message, encrypt, headroom)
}

// PackBuffer encodes message, encrypting the encoded bytes when encrypt is true.
func (l *GateLinker) PackBuffer(message any, encrypt bool) ([]byte, error) {
	return packBuffer(l.opts.Codec, l.opts.Encryptor, message, encrypt)
}

// WatchUserLocate watches user locate events and keeps the local source cache in sync.
func (l *GateLinker) WatchUserLocate() {
	if l.opts.Locator == nil {
		return
	}

	startWatch(l.watches, func(ctx context.Context) (locate.Watcher, error) {
		w, err := l.opts.Locator.Watch(ctx, cluster.Gate.String())
		if err != nil {
			return nil, err
		}
		return locationWatch{Watcher: w, reset: l.resetLocations}, nil
	}, func(events []*locate.Event) {
		for _, event := range events {
			switch event.Type {
			case locate.BindGate:
				l.rememberGate(event.UID, event.InsID)
			case locate.UnbindGate:
				l.forgetGate(event.UID, event.InsID)
			default:
				// ignore
			}
		}
	})
}

// WatchClusterInstance watches cluster instance changes and refreshes the dispatcher.
func (l *GateLinker) WatchClusterInstance() {
	startWatch(l.watches, func(ctx context.Context) (registry.Watcher, error) {
		return l.opts.Registry.Watch(ctx, cluster.Gate.String())
	}, func(services []*registry.ServiceInstance) {
		l.dispatcher.ReplaceServices(services...)
		l.builder.UpdateEndpoints(l.dispatcher.Endpoints())
	})
}
