package client

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/component"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/info"
	"github.com/dobyte/due/v2/core/security/handshake"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/packetbuf"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/mode"
	"github.com/dobyte/due/v2/network"
	"github.com/dobyte/due/v2/packet"
	"github.com/dobyte/due/v2/utils/xcall"
)

// HookHandler is the hook handler of the client.
type HookHandler func(proxy *Proxy)

// RouteHandler is the route handler of the client.
//
// The Context is valid only for the duration of the call and must not be retained after the handler
// returns. A route may be handled before the Connect event is delivered or before Dial returns, so
// do not assume that connection state initialized by Connect listeners is ready.
type RouteHandler func(ctx *Context)

// EventHandler is the event handler of the client.
type EventHandler func(conn *Conn)

// Client is the client component.
//
// It dials connections to the server and provides registration of routes, events and hooks as
// well as message sending and receiving.
type Client struct {
	component.Base
	encoder             packetbuf.Encoder  // shared by all connections of this client
	opts                *options           // options
	ctx                 context.Context    // context
	cancel              context.CancelFunc // cancel function
	proxy               *Proxy             // client proxy
	state               atomic.Int32       // client state
	rw1                 sync.Mutex         // registration lock, guards concurrent registration of routes, events and hooks
	hooks               atomic.Value       // hook handlers (map[cluster.Hook][]HookHandler)
	routesPublished     bool               // Protected by rw1. Old callbacks can outlive Destroy.
	routes              atomic.Value       // route handlers (map[int32][]RouteHandler)
	events              atomic.Value       // event handlers (map[cluster.Event][]EventHandler)
	defaultRouteHandler atomic.Value       // default route handler (RouteHandler)
	ctxPool             *sync.Pool         // route context pool
	rw2                 sync.RWMutex       // connection lock, guards concurrent access to the connection table
	conns               sync.Map           // connection table (network.Conn -> *Conn)
}

// NewClient returns a new client component configured by the given options.
func NewClient(opts ...Option) *Client {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	c := &Client{}
	c.opts = o
	c.proxy = newProxy(c)
	c.hooks.Store(make(map[cluster.Hook][]HookHandler))
	c.routes.Store(make(map[int32][]RouteHandler))
	c.events.Store(make(map[cluster.Event][]EventHandler))
	c.defaultRouteHandler.Store(RouteHandler(nil))
	c.ctxPool = &sync.Pool{New: func() any { return &Context{} }}
	c.ctx, c.cancel = context.WithCancel(o.ctx)
	c.state.Store(int32(cluster.Shut))

	return c
}

// Name returns the client name.
func (c *Client) Name() string {
	return c.opts.name
}

// Init initializes the client.
//
// It validates required configuration such as the network client and codec, terminating the
// process when they are missing, and then triggers the Init hook.
func (c *Client) Init() {
	if c.opts.client == nil {
		log.Fatal("client plugin is not injected")
	}

	if c.opts.codec == nil {
		log.Fatal("codec plugin is not injected")
	}

	c.runHookFunc(cluster.Init)
}

// Start starts the component.
func (c *Client) Start() {
	c.rw1.Lock()

	if !c.state.CompareAndSwap(int32(cluster.Shut), int32(cluster.Work)) {
		c.rw1.Unlock()
		return
	}

	c.routesPublished = true
	c.opts.client.OnConnect(c.handleConnect)
	c.opts.client.OnDisconnect(c.handleDisconnect)
	c.opts.client.OnReceive(c.handleReceive)
	c.opts.client.OnHandshake(c.handleHandshake)

	c.rw1.Unlock()

	c.printInfo()

	c.runHookFunc(cluster.Start)
}

// Close closes the client.
func (c *Client) Close() {
	if !c.state.CompareAndSwap(int32(cluster.Work), int32(cluster.Hang)) {
		if !c.state.CompareAndSwap(int32(cluster.Busy), int32(cluster.Hang)) {
			return
		}
	}

	c.runHookFunc(cluster.Close)
}

// Destroy destroys the client.
//
// It marks the client as shut, closes every connection and triggers the Destroy hook.
func (c *Client) Destroy() {
	if !c.state.CompareAndSwap(int32(cluster.Hang), int32(cluster.Shut)) {
		return
	}

	c.cancel()

	conns := make([]*Conn, 0)

	c.rw2.Lock()
	c.conns.Range(func(_, conn any) bool {
		conns = append(conns, conn.(*Conn))
		return true
	})
	c.conns.Clear()
	c.rw2.Unlock()

	var wg sync.WaitGroup
	wg.Add(len(conns))

	// Close the connections concurrently: a graceful close may dwell for the transport close
	// timeout, so closing them serially would multiply that delay by the number of connections.
	for _, cc := range conns {
		go func(cc *Conn) {
			defer wg.Done()
			_ = cc.Close()
		}(cc)
	}

	wg.Wait()

	c.runHookFunc(cluster.Destroy)
}

// Proxy returns the client proxy.
func (c *Client) Proxy() *Proxy {
	return c.proxy
}

// handleDisconnect handles a closed connection. It removes the connection from the connection
// table and triggers the disconnect event.
func (c *Client) handleDisconnect(conn network.Conn) {
	val, ok := c.conns.Load(conn)
	if !ok {
		return
	}

	cc := val.(*Conn)
	connected := cc.signalClosed()
	c.conns.Delete(conn)

	if handlers, ok := c.events.Load().(map[cluster.Event][]EventHandler)[cluster.Disconnect]; connected && ok {
		for _, handler := range handlers {
			safeCallEventHandler(handler, cc)
		}
	}
}

// handleReceive handles a received message. It unpacks the message and dispatches it to the
// matching route handler, falling back to the default route handler when the route is not
// registered.
func (c *Client) handleReceive(conn network.Conn, buf buffer.Buffer) {
	val, ok := c.conns.Load(conn)
	if !ok {
		buf.Release()
		return
	}

	cc := val.(*Conn)

	route, seq, data, err := packet.UnpackMessage(buf)
	if err != nil {
		buf.Release()
		log.Errorf("unpack message failed: %v", err)
		return
	}

	// Decrypt once when session security is enabled, so that Parse is idempotent and every
	// handler registered for the route shares the same plaintext.
	if c.opts.security != nil {
		session := cc.security.Load()
		if session == nil {
			buf.Release()
			log.Errorf("session security is not established")
			return
		}

		payload := data.Bytes()
		output := buffer.MallocBytes(max(1, len(payload)))
		plaintext, err := session.OpenMessage(output.Bytes()[:0], payload, handshake.ServerToClient, route, seq)
		if err != nil {
			output.Release()
			buf.Release()
			log.Errorf("open secure message failed, route: %d, seq: %d, err: %v", route, seq, err)
			return
		}

		buf.Release()
		output.Truncate(len(plaintext))
		buf = output
		data = buf
	}

	handlers, registered := c.routes.Load().(map[int32][]RouteHandler)[route]
	switch {
	case registered && len(handlers) > 0:
		ctx := c.acquireContext(cc, route, seq, data)
		for _, handler := range handlers {
			safeCallRouteHandler(handler, ctx)
		}
		c.releaseContext(ctx)
	case !registered:
		if handler := c.defaultRouteHandler.Load().(RouteHandler); handler != nil {
			ctx := c.acquireContext(cc, route, seq, data)
			safeCallRouteHandler(handler, ctx)
			c.releaseContext(ctx)
		} else if mode.IsDebugMode() {
			log.Debugf("route handler is not registered, route: %v", route)
		}
	}

	buf.Release()
}

// acquireContext obtains a route context from the pool and initializes it.
func (c *Client) acquireContext(conn *Conn, route, seq int32, buf buffer.Buffer) *Context {
	ctx := c.ctxPool.Get().(*Context)
	ctx.ctx = context.Background()
	ctx.conn = conn
	ctx.route = route
	ctx.seq = seq
	ctx.buf = buf
	return ctx
}

// releaseContext clears and recycles a route context.
func (c *Client) releaseContext(ctx *Context) {
	ctx.reset()
	c.ctxPool.Put(ctx)
}

// handleHandshake handles a received handshake frame and hands it to the pending handshake of the
// connection.
func (c *Client) handleHandshake(conn network.Conn, buf buffer.Buffer) {
	val, ok := c.conns.Load(conn)
	if !ok {
		buf.Release()
		return
	}

	payload, err := packet.ExtractHandshake(buf)
	if err != nil {
		buf.Release()
		log.Errorf("extract handshake frame failed: %v", err)
		return
	}

	val.(*Conn).deliverHandshake(payload)
	buf.Release()
}

// handleConnect records the wrapped connection as soon as the transport reports it.
//
// Transports deliver the connect handler before the first frame and before the disconnect callback,
// so recording the connection here keeps a message or a disconnect that arrives before Dial returns
// from being dropped. A connection reported while the client is closing is not recorded; a dial
// that is still in flight observes the state change and rejects the connection.
func (c *Client) handleConnect(conn network.Conn) {
	c.rw2.Lock()
	if st := c.getState(); st == cluster.Work || st == cluster.Busy {
		c.registerConnLocked(conn)
	}
	c.rw2.Unlock()
}

// newConn wraps a network connection for the client.
func newConn(client *Client, conn network.Conn) *Conn {
	cc := &Conn{conn: conn, client: client, closedCh: make(chan struct{})}

	if client.opts.security != nil {
		cc.handshakeCh = make(chan []byte, 1)
	}

	return cc
}

// registerConnLocked returns the wrapped connection of conn and records it when the transport
// connect handler has not done so. The caller must hold rw2.
func (c *Client) registerConnLocked(conn network.Conn) *Conn {
	if value, ok := c.conns.Load(conn); ok {
		return value.(*Conn)
	}

	cc := newConn(c, conn)
	c.conns.Store(conn, cc)

	return cc
}

// dial dials a connection to the server.
func (c *Client) dial(opts ...DialOption) (*Conn, error) {
	if st := c.getState(); st != cluster.Work && st != cluster.Busy {
		return nil, errors.ErrClientShut
	}

	o := &dialOptions{attrs: make(map[string]any)}
	for _, opt := range opts {
		opt(o)
	}

	conn, err := c.opts.client.Dial(o.addr)
	if err != nil {
		return nil, err
	}

	// The transport reports the connection through the connect handler while Dial is still running,
	// so the wrapper usually exists already; register it here for transports that do not.
	c.rw2.Lock()
	if st := c.getState(); st != cluster.Work && st != cluster.Busy {
		c.conns.Delete(conn)
		c.rw2.Unlock()
		_ = conn.Close()
		return nil, errors.ErrClientShut
	}
	cc := c.registerConnLocked(conn)
	c.rw2.Unlock()

	// The connection may have been closed before Dial returned; the disconnect callback already
	// marked the wrapper, so report the closure instead of returning a dead connection.
	if cc.isClosed() || conn.State() != network.ConnOpened {
		c.rw2.Lock()
		c.conns.Delete(conn)
		c.rw2.Unlock()
		return nil, errors.ErrConnectionClosed
	}

	for key, value := range o.attrs {
		cc.SetAttr(key, value)
	}

	if c.opts.security != nil {
		if err = cc.handshake(); err != nil {
			c.rw2.Lock()
			c.conns.Delete(conn)
			c.rw2.Unlock()
			_ = conn.Close()
			return nil, err
		}
	}

	if handlers, ok := c.events.Load().(map[cluster.Event][]EventHandler)[cluster.Connect]; ok {
		for _, handler := range handlers {
			safeCallEventHandler(handler, cc)
		}
	}
	if !cc.markConnected() {
		if handlers, ok := c.events.Load().(map[cluster.Event][]EventHandler)[cluster.Disconnect]; ok {
			for _, handler := range handlers {
				safeCallEventHandler(handler, cc)
			}
		}
		return nil, errors.ErrConnectionClosed
	}

	return cc, nil
}

// addEventListener adds an event handler for the given event.
func (c *Client) addEventListener(event cluster.Event, handler EventHandler) {
	c.rw1.Lock()
	defer c.rw1.Unlock()

	if c.getState() != cluster.Shut {
		log.Warnf("client is working, can't add event handler")
		return
	}

	oldEvents := c.events.Load().(map[cluster.Event][]EventHandler)
	newEvents := maps.Clone(oldEvents)
	newEvents[event] = append(newEvents[event], handler)

	c.events.Store(newEvents)
}

// addRouteHandler adds a route handler for the given route.
func (c *Client) addRouteHandler(route int32, handler RouteHandler) {
	c.rw1.Lock()
	defer c.rw1.Unlock()

	if c.getState() != cluster.Shut {
		log.Warnf("client is working, can't add route handler")
		return
	}

	// Before the first Start no transport callback can observe the table.
	// Once published, keep previous snapshots immutable even after shutdown.
	routes := c.routes.Load().(map[int32][]RouteHandler)
	if c.routesPublished {
		routes = maps.Clone(routes)
	}
	routes[route] = append(routes[route], handler)
	c.routes.Store(routes)
}

// setDefaultRouteHandler sets the default route handler that serves every unregistered route. It
// may be set only once.
func (c *Client) setDefaultRouteHandler(handler RouteHandler) {
	c.rw1.Lock()
	defer c.rw1.Unlock()

	if c.getState() != cluster.Shut {
		log.Warnf("client is working, can't set default route handler")
		return
	}

	if cur := c.defaultRouteHandler.Load().(RouteHandler); cur != nil {
		log.Warnf("default route handler is already set")
		return
	}

	c.defaultRouteHandler.Store(handler)
}

// addHookListener adds a hook listener for the given hook.
func (c *Client) addHookListener(hook cluster.Hook, handler HookHandler) {
	c.rw1.Lock()
	defer c.rw1.Unlock()

	if hook != cluster.Destroy && c.getState() != cluster.Shut {
		log.Warnf("client is working, can't add hook handler")
		return
	}

	oldHooks := c.hooks.Load().(map[cluster.Hook][]HookHandler)
	newHooks := maps.Clone(oldHooks)
	newHooks[hook] = append(newHooks[hook], handler)

	c.hooks.Store(newHooks)
}

// getState returns the client state.
func (c *Client) getState() cluster.State {
	return cluster.State(c.state.Load())
}

// runHookFunc runs every listener of the given hook and waits for all of them to finish.
func (c *Client) runHookFunc(hook cluster.Hook) {
	handlers, ok := c.hooks.Load().(map[cluster.Hook][]HookHandler)[hook]
	if !ok {
		return
	}

	wg := &sync.WaitGroup{}
	wg.Add(len(handlers))

	for i := range handlers {
		handler := handlers[i]
		xcall.Go(func() {
			defer wg.Done()

			handler(c.proxy)
		})
	}

	wg.Wait()
}

// printInfo prints basic component information such as the client name, codec, protocol and
// encryptor.
func (c *Client) printInfo() {
	rows := make([]string, 0, 4)
	rows = append(rows, fmt.Sprintf("Name: %s", c.Name()))
	rows = append(rows, fmt.Sprintf("Codec: %s", c.opts.codec.Name()))
	rows = append(rows, fmt.Sprintf("Protocol: %s", c.opts.client.Protocol()))

	if c.opts.security != nil {
		rows = append(rows, "Security: enabled")
	} else {
		rows = append(rows, "Security: disabled")
	}

	if c.opts.encryptor != nil {
		rows = append(rows, fmt.Sprintf("Encryptor: %s", c.opts.encryptor.Name()))
	} else {
		rows = append(rows, "Encryptor: -")
	}

	info.Print("Client", rows...)
}
