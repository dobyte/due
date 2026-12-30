// Package gate implements the gate server component.
package gate

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/component"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/info"
	"github.com/dobyte/due/v2/core/net"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/gate"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/network"
	"github.com/dobyte/due/v2/registry"
	taskpool "github.com/dobyte/due/v2/task"
	"github.com/dobyte/due/v2/utils/xcall"
)

// Gate is the gate server component.
type Gate struct {
	component.Base
	userBindings bindingLocks              // serializes user binding changes
	connBindings bindingLocks              // serializes connection binding changes
	opts         *options                  // gate options
	ctx          context.Context           // component context
	cancel       context.CancelFunc        // cancels the component context
	state        atomic.Int32              // component state
	proxy        *proxy                    // gate proxy
	instance     *registry.ServiceInstance // registered service instance
	registryMu   sync.Mutex                // serializes service instance registration with state refreshes
	session      *session                  // connection and user sessions
	linker       *gate.Server              // internal link server
	limiter      *connLimiter              // connection rate limiter
	guard        *guard                    // per-IP admission and ban guard
	security     *securityManager          // session security manager
	mu           sync.Mutex                // serializes connection admission with the transition to Hang or Shut
	pending      atomic.Int64              // admitted connections awaiting cleanup
	drained      chan struct{}             // releases Close on cleanup or forced teardown
	drainOnce    sync.Once
	destroyBy    atomic.Pointer[time.Time]
	cleanupCtx   context.Context // registration and location work, separate from event delivery
	stopCleanup  context.CancelFunc
}

// NewGate returns a new gate server component configured by the given options.
func NewGate(opts ...Option) *Gate {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	g := &Gate{}
	g.opts = o
	g.ctx, g.cancel = context.WithCancel(o.ctx)
	g.cleanupCtx, g.stopCleanup = context.WithCancel(g.ctx)
	g.drained = make(chan struct{})
	g.proxy = newProxy(g)
	g.session = newSession()
	g.guard = newGuard(o.guard)
	g.state.Store(int32(cluster.Shut))

	if o.security != nil && o.security.signer != nil {
		g.security = newSecurityManager(g, o.security)
	}

	if o.limiter != nil && o.limiter.normalize() {
		g.limiter = newConnLimiter(o.limiter)
	}

	g.guard.setRateLimited(g.limiter != nil)

	return g
}

// Name returns the component name.
func (g *Gate) Name() string {
	return g.opts.name
}

// Init initializes the component.
//
// It validates whether the instance ID and the required components (server, locator and registry)
// have been injected.
func (g *Gate) Init() {
	if g.opts.id == "" {
		log.Fatal("instance id can not be empty")
	}

	if g.opts.server == nil {
		log.Fatal("server component is not injected")
	}

	if g.opts.locator == nil {
		log.Fatal("locator component is not injected")
	}

	if g.opts.registry == nil {
		log.Fatal("registry component is not injected")
	}
}

// Start starts the component.
//
// It starts the network server and the internal link server in turn, registers the service
// instance, watches user locations and cluster instances, and prints the component information.
func (g *Gate) Start() {
	if !g.state.CompareAndSwap(int32(cluster.Shut), int32(cluster.Work)) {
		return
	}

	if g.limiter != nil {
		g.limiter.start(g.ctx)
	}

	g.guard.start(g.ctx)

	g.startNetworkServer()

	g.startLinkerServer()

	g.registerServiceInstance()

	g.proxy.watch()

	g.printInfo()
}

// Close closes the gate.
//
// It switches the state to Hang and refreshes the service instance state, then waits for all
// online client sessions to exit naturally (graceful shutdown semantics).
func (g *Gate) Close() {
	g.mu.Lock()
	if !g.state.CompareAndSwap(int32(cluster.Work), int32(cluster.Hang)) {
		if !g.state.CompareAndSwap(int32(cluster.Busy), int32(cluster.Hang)) {
			g.mu.Unlock()
			return
		}
	}
	g.mu.Unlock()

	g.refreshServiceInstance()

	g.signalDrained()
	<-g.drained
}

// signalDrained checks the count only after admission has stopped. A transient
// zero while the gate is accepting connections must not end a later shutdown.
func (g *Gate) signalDrained() {
	if state := g.getState(); (state == cluster.Hang || state == cluster.Shut) && g.pending.Load() == 0 {
		g.drainOnce.Do(func() { close(g.drained) })
	}
}

// SetDestroyDeadline supplies the container's absolute deadline before Destroy.
// Standalone gates use the same five-second window starting at Destroy.
func (g *Gate) SetDestroyDeadline(deadline time.Time) {
	g.destroyBy.Store(&deadline)
}

// Destroy destroys the component.
//
// It deregisters the service instance, stops network admission, finishes
// disconnect notifications, closes the internal links and cancels the component.
func (g *Gate) Destroy() {
	g.mu.Lock()
	if !g.state.CompareAndSwap(int32(cluster.Hang), int32(cluster.Shut)) {
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()

	deadline := time.Now().Add(5 * time.Second)
	if outer := g.destroyBy.Load(); outer != nil && outer.Before(deadline) {
		deadline = *outer
	}
	// Cap registry and locator work first. Leave time to enqueue and flush
	// Disconnect even when an unbind uses its entire local timeout.
	cleanup := time.AfterFunc(time.Until(deadline.Add(-time.Second)), g.stopCleanup)
	defer cleanup.Stop()
	writes, cancelWrites := context.WithDeadline(context.Background(), deadline.Add(-500*time.Millisecond))
	defer cancelWrites()
	final, cancelFinal := context.WithDeadline(context.Background(), deadline.Add(-100*time.Millisecond))
	defer cancelFinal()
	// A full queue can block a producer before drain starts. Close on
	// expiry to unblock it, and join that close before tearing down the gate.
	closed := make(chan struct{})
	stop := context.AfterFunc(writes, func() {
		g.proxy.close(final)
		close(closed)
	})

	g.deregisterServiceInstance()
	g.stopNetworkServer()

	g.signalDrained()
	select {
	case <-g.drained:
		// The three-second flush window starts after producers finish and
		// cannot extend the overall deadline.
		ctx, cancel := context.WithTimeout(writes, 3*time.Second)
		if err := g.proxy.nodeLinker.Drain(ctx); err != nil {
			log.Warnf("drain node writes failed, gid: %s, err: %v", g.opts.id, err)
		}
		cancel()
	case <-writes.Done():
		g.drainOnce.Do(func() { close(g.drained) })
		log.Warnf("disconnect cleanup timed out, gid: %s, pending: %d", g.opts.id, g.pending.Load())
	}

	if stop() {
		g.proxy.close(final)
	} else {
		<-closed
	}
	g.stopLinkerServer()

	g.cancel()

	if g.limiter != nil {
		g.limiter.stop()
	}

	g.guard.stop()
}

// startNetworkServer starts the network server.
//
// It registers the connect, disconnect and receive handlers and starts the network server,
// logging a fatal error when startup fails. Handshake frames are routed to the security manager
// and bypass the connection rate limiter, so the handshake is never blocked by an exhausted
// business frame budget.
func (g *Gate) startNetworkServer() {
	g.opts.server.OnConnect(g.handleConnect)
	g.opts.server.OnDisconnect(g.handleDisconnect)
	g.opts.server.OnReceive(g.handleReceive)

	if g.security != nil {
		// Handshake frames intentionally bypass the connection rate limiter.
		g.opts.server.OnHandshake(g.security.handleHandshake)
	}

	if err := g.opts.server.Start(); err != nil {
		log.Fatalf("network server start failed: %v", err)
	}
}

// stopNetworkServer stops the network server and shuts down the session security state, logging an
// error when stopping fails.
func (g *Gate) stopNetworkServer() {
	if err := g.opts.server.Stop(); err != nil {
		log.Errorf("network server stop failed: %v", err)
	}

	if g.security != nil {
		g.security.shutdown()
	}
}

// handleConnect handles a newly opened connection.
//
// The per-IP guard runs outside the connection admission lock so that IP parsing and shard locking
// do not serialize every new connection. The state is checked again under the lock before the
// session is registered; a connection admitted while the gate transitions to Hang or Shut is
// removed from the guard and closed.
func (g *Gate) handleConnect(conn network.Conn) {
	cid := conn.ID()

	if state := g.getState(); state != cluster.Work && state != cluster.Busy {
		closeConnAsync(conn)
		return
	}

	if !g.guard.admit(conn) {
		return
	}

	g.mu.Lock()
	if state := g.getState(); state == cluster.Work || state == cluster.Busy {
		g.pending.Add(1)

		if g.security != nil {
			g.session.addConn(g.security.wrap(conn))
			g.mu.Unlock()

			// A handshake frame may have arrived before this callback (some transports start the
			// read loop first); process it now that the session has been registered.
			g.security.acceptPending(conn)
		} else {
			g.session.addConn(conn)
			g.mu.Unlock()
			g.proxy.trigger(g.ctx, cluster.Connect, cid, conn.UID())
		}
	} else {
		g.mu.Unlock()
		g.guard.remove(conn)
		closeConnAsync(conn)
	}
}

// closeConnAsync closes conn in another goroutine because the connect callback runs inside the
// transport read loop, and a transport's Close waits for that loop to exit.
func closeConnAsync(conn network.Conn) {
	ref := newConnRef(conn.ID(), conn)
	xcall.Go(func() {
		if err := ref.graceClose(); err != nil {
			log.Warnf("close conn failed: %v", err)
		}
	})
}

// handleDisconnect handles a closed connection.
//
// For a connection whose session is registered, it removes the local session synchronously and
// queues the location cleanup and the Disconnect event for asynchronous delivery, completing the
// cleanup count once that work finishes; a connection that is not registered (rejected during
// the closing phase) only has its rate limiter bucket and guard entry released. When session
// security is enabled, the Disconnect event is triggered only for a connection whose Connect event
// was committed, and it waits for an in-flight Connect delivery, so the two events always arrive in
// order: the Connect event is deferred until the handshake is confirmed and the Disconnect event is
// skipped entirely when the connection is removed first. RemConn atomically performs the existence
// check and removal, so when concurrent duplicate disconnects happen only the first call takes
// effect, so each admitted connection decrements the pending count once.
func (g *Gate) handleDisconnect(conn network.Conn) {
	var (
		cid   = conn.ID()
		state *securityState
	)

	if g.security != nil {
		conn = g.security.unwrap(conn)

		// Removing the security state returns it to the event delivery path, which orders the
		// Disconnect event with a Connect delivery that may still be in flight.
		state = g.security.remove(cid)
	}

	// Release the limiter bucket even when the session was never admitted: frames can arrive before
	// the admission or while the connection is closing, so the bucket may have no session owner.
	if g.limiter != nil {
		g.limiter.remove(cid)
	}

	// Release the IP entry reference even when the session was never admitted.
	g.guard.remove(conn)

	if g.session.remConn(conn) {
		uid := conn.UID()

		// The local session is gone, so the remaining work no longer needs the connection. Queue
		// it so a slow locator does not hold the close callback, and release the wait count after
		// the cleanup and the teardown notification have finished.
		taskpool.Add(func() {
			var userLock *bindingLock

			if uid != 0 {
				// Remove the local connection before waiting for a pending location write. Bind
				// either observes the removal before writing, or this cleanup follows its write.
				userLock = g.userBindings.lock(uid)
				if online, _ := g.session.has(cluster.User, uid); !online {
					ctx, cancel := context.WithTimeout(g.cleanupCtx, 3*time.Second)
					defer cancel()
					_ = g.proxy.cleanupGate(ctx, cid, uid)
				}
			}

			if g.security != nil {
				g.security.deliverDisconnect(state, cid, uid)
			} else {
				g.proxy.trigger(g.ctx, cluster.Disconnect, cid, uid)
			}

			if g.pending.Add(-1) == 0 {
				g.signalDrained()
			}

			if userLock != nil {
				userLock.unlock()
			}
		})
	}
}

// handleReceive handles a received business message and delivers the client message to the
// matching business node. Heartbeat frames are handled by the network server before this handler.
// When session security is enabled, handshake frames are routed to the security manager and
// therefore bypass the connection rate limiter.
func (g *Gate) handleReceive(conn network.Conn, buf buffer.Buffer) {
	if g.limiter != nil {
		allowed, closeConn := g.limiter.allow(conn.ID())
		if !allowed {
			buf.Release()

			if closeConn {
				// A strike may ban the IP and close every tracked connection, including this one,
				// asynchronously. Only close this connection here when no ban was triggered.
				if g.guard.strike(conn) {
					return
				}

				// A transport's Close waits for the connection read loop to exit, and this handler
				// runs inside that loop, so the close must be deferred. The security manager closes
				// connections the same way for the same reason.
				cid := conn.ID()
				xcall.Go(func() {
					if err := conn.CloseIf(cid); err != nil &&
						!errors.Is(err, errors.ErrConnectionClosed) &&
						!errors.Is(err, errors.ErrConnectionNotOpened) {
						log.Warnf("close conn failed: cid = %d, err = %v", cid, err)
					}
				})
			}

			return
		}
	}

	if g.security != nil && g.security.decrypt(conn, buf) {
		return
	}

	g.proxy.deliver(g.ctx, conn, 0, 0, buf)
}

// startLinkerServer starts the transport server.
//
// It creates and asynchronously starts the internal RPC link server.
func (g *Gate) startLinkerServer() {
	linker, err := gate.NewServerWithBorrowedTargets(&provider{gate: g}, &gate.ServerOptions{
		Addr:   g.opts.addr,
		Expose: g.opts.expose,
	})
	if err != nil {
		log.Fatalf("linker server create failed: %v", err)
	}

	if err = linker.Start(); err != nil {
		log.Fatalf("linker server start failed: %v", err)
	}

	g.linker = linker
}

// stopLinkerServer stops the internal RPC link server, logging an error when stopping fails.
func (g *Gate) stopLinkerServer() {
	if g.linker == nil {
		return
	}

	if err := g.linker.Stop(); err != nil {
		log.Errorf("linker server stop failed: %v", err)
	}
}

// registerServiceInstance registers the service instance.
//
// It builds the gate service instance information and registers it with the service registry.
func (g *Gate) registerServiceInstance() {
	instance := &registry.ServiceInstance{
		ID:       g.opts.id,
		Name:     cluster.Gate.String(),
		Kind:     cluster.Gate.String(),
		Alias:    g.opts.name,
		Endpoint: g.linker.Endpoint().String(),
		Metadata: g.opts.metadata,
	}

	g.registryMu.Lock()
	g.instance = instance
	err := g.doRegisterServiceInstance()
	g.registryMu.Unlock()

	if err != nil {
		log.Fatalf("register cluster instance failed: %v", err)
	}
}

// refreshServiceInstance re-registers the service instance with the current state.
func (g *Gate) refreshServiceInstance() {
	if err := g.doRefreshServiceInstance(); err != nil {
		log.Errorf("refresh cluster instance failed: %v", err)
	}
}

// deregisterServiceInstance removes this gate's service instance from the service registry.
//
// It takes the same lock as the refresh path, so an in-flight refresh completes before the
// deregistration and a later refresh cannot register the instance again.
func (g *Gate) deregisterServiceInstance() {
	g.registryMu.Lock()

	// The instance does not exist until Start has registered it, so there is nothing to
	// deregister when the gate is destroyed before the registration completes.
	if g.instance == nil {
		g.registryMu.Unlock()
		return
	}

	ctx, cancel := context.WithTimeout(g.cleanupCtx, 3*time.Second)
	err := g.opts.registry.Deregister(ctx, g.instance)
	cancel()
	g.registryMu.Unlock()

	if err != nil {
		log.Errorf("deregister cluster instance failed: %v", err)
	}
}

// doRegisterServiceInstance registers the service instance with the current state under a timeout.
// The caller must hold registryMu.
func (g *Gate) doRegisterServiceInstance() error {
	g.instance.State = g.getState().String()

	ctx, cancel := context.WithTimeout(g.cleanupCtx, 3*time.Second)
	err := g.opts.registry.Register(ctx, g.instance)
	cancel()

	return err
}

// doRefreshServiceInstance re-registers the service instance with the current state.
//
// A refresh that arrives before the initial registration has nothing to publish, because Start
// registers the instance with the state at that point. It also skips the registration once the gate
// is shut, so a refresh delayed past Destroy cannot register the instance again after the
// deregistration.
func (g *Gate) doRefreshServiceInstance() error {
	g.registryMu.Lock()
	defer g.registryMu.Unlock()

	if g.isShut() || g.instance == nil {
		return nil
	}

	return g.doRegisterServiceInstance()
}

// getState returns the current state.
func (g *Gate) getState() cluster.State {
	return cluster.State(g.state.Load())
}

// setState updates the state, which may only switch between Work and Busy. On success it refreshes
// the service instance with the new state.
func (g *Gate) setState(state cluster.State) error {
	if state < cluster.Work || state > cluster.Busy {
		return errors.ErrIllegalOperation
	}

	switch curr := g.getState(); curr {
	case cluster.Work, cluster.Busy:
		if curr == state {
			return nil
		}

		if g.state.CompareAndSwap(int32(curr), int32(state)) {
			return g.doRefreshServiceInstance()
		} else {
			return errors.ErrIllegalOperation
		}
	default:
		return errors.ErrIllegalOperation
	}
}

// isShut reports whether the current state is Shut.
func (g *Gate) isShut() bool {
	return g.getState() == cluster.Shut
}

// printInfo prints the gate node configuration in an information box.
func (g *Gate) printInfo() {
	rows := make([]string, 0, 6)
	rows = append(rows, fmt.Sprintf("ID: %s", g.opts.id))
	rows = append(rows, fmt.Sprintf("Name: %s", g.Name()))
	rows = append(rows, fmt.Sprintf("Link: %s", g.linker.ExposeAddr()))
	rows = append(rows, fmt.Sprintf("Server: [%s] %s", g.opts.server.Protocol(), net.FulfillAddr(g.opts.server.Addr())))
	rows = append(rows, fmt.Sprintf("Locator: %s", g.opts.locator.Name()))
	rows = append(rows, fmt.Sprintf("Registry: %s", g.opts.registry.Name()))

	if g.security != nil {
		rows = append(rows, "Security: enabled")
	} else {
		rows = append(rows, "Security: disabled")
	}

	info.Print("Gate", rows...)
}
