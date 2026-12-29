package client

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dobyte/due/v2/errors"
	"github.com/petermattis/goid"
	cli "github.com/smallnest/rpcx/client"
)

// Keep OneClient's discovery, auth, selectors and user selection plugins.
// In v1.9.4 an empty selection stops Go before it opens a socket. Only Due
// requests capture the selection here. Native calls keep the SDK's own pool.
type routingPlugins struct {
	cli.PluginContainer
	discovery *poolDiscovery
	managed   bool // Only the built-in container dispatches callbacks exclusively through All.
}

type callHooks struct {
	prePost      bool
	beforeEncode bool
}

// A replacement PluginContainer can override Do methods even when All is empty.
// Keep its full callback path. Plugins are configured before concurrent use.
func (p *routingPlugins) callHooks() callHooks {
	if !p.managed {
		return callHooks{prePost: true, beforeEncode: true}
	}
	var hooks callHooks
	for _, plugin := range p.All() {
		switch plugin.(type) {
		case cli.PreCallPlugin, cli.PostCallPlugin:
			hooks.prePost = true
		}
		if _, ok := plugin.(cli.ClientBeforeEncodePlugin); ok {
			hooks.beforeEncode = true
		}
	}
	return hooks
}

type selectionKey struct{}

// Native SetPlugins can replace the entire container during configuration.
// Wrap it once before the first Due call, including concurrent first calls
// from different handles for the same pool member.
func (c *Client) wrapPlugins() *routingPlugins {
	c.builder.poolMu.Lock()
	defer c.builder.poolMu.Unlock()
	var (
		plugins   *routingPlugins
		container = c.cli.GetPlugins()
	)
	if plugins, ok := container.(*routingPlugins); ok {
		return plugins
	}
	if container == nil {
		container = cli.NewPluginContainer()
	}
	plugins = &routingPlugins{PluginContainer: container, discovery: c.discovery}
	c.cli.SetPlugins(plugins)
	return plugins
}

func (p *routingPlugins) DoWrapSelect(next cli.SelectFunc) cli.SelectFunc {
	selectNode := p.PluginContainer.DoWrapSelect(next)
	return func(ctx context.Context, service, method string, args any) string {
		key := selectNode(ctx, service, method, args)
		if dst, ok := ctx.Value(selectionKey{}).(*string); ok {
			*dst = key
			return ""
		}
		return key
	}
}

func (c *Client) selectPeer(ctx context.Context, service, method string, args any) (string, error) {
	var key string
	ctx = context.WithValue(ctx, selectionKey{}, &key)
	_, err := c.cli.Go(ctx, service, method, args, nil, nil)
	if err == cli.ErrXClientNoServer && key != "" {
		return key, nil
	}
	if err == nil {
		return "", errors.New("rpcx: selection hook missing")
	}
	return "", err
}

type peerKey struct {
	owner   *cli.OneClient
	plugins *routingPlugins
	service string
	address string
}

func (d *poolDiscovery) contains(address string) bool {
	for _, pair := range d.GetServices() {
		if pair.Key == address {
			return true
		}
	}
	return false
}

// Take one snapshot per discovery, even when a pool has many members.
func (b *Builder) prunePeers() {
	snapshots := make(map[*poolDiscovery]map[string]bool)
	b.peers.Range(func(_, value any) bool {
		var (
			p = value.(*peer)
			d = p.key.plugins.discovery
		)
		if d == nil {
			return true
		}
		if snapshots[d] == nil {
			snapshots[d] = make(map[string]bool)
			for _, pair := range d.GetServices() {
				snapshots[d][pair.Key] = true
			}
		}
		if !snapshots[d][p.key.address] {
			p.retire()
		}
		return true
	})
}

// The cache and each admitted attempt hold one reference. Discovery removal
// drains existing calls. A broken stream fails all remaining requests.
type peer struct {
	cache       *sync.Map
	key         peerKey
	conn        net.Conn
	opts        cli.Option
	refs        atomic.Int64
	closed      atomic.Bool
	done        chan struct{}
	writer      chan struct{}
	interrupted chan struct{} // only accessed by the current writer and its cancellation callback
	writeFailed atomic.Bool   // a reentrant warm-up can fail before publication
	seq         atomic.Uint64
	pendingMu   sync.Mutex
	pending     map[uint64]*pendingCall
}

func (p *peer) release() {
	if p.refs.Add(-1) == 0 {
		p.shutdown(cli.ErrShutdown)
	}
}

func (p *peer) retire() {
	if p.cache.CompareAndDelete(p.key, p) {
		p.release()
	}
}

func (b *Builder) acquirePeer(key peerKey) *peer {
	value, ok := b.peers.Load(key)
	if !ok {
		return nil
	}
	p := value.(*peer)
	for n := p.refs.Load(); n > 0; n = p.refs.Load() {
		if p.refs.CompareAndSwap(n, n+1) {
			if current, _ := b.peers.Load(key); current == p && !p.closed.Load() && !p.writeFailed.Load() {
				return p
			}
			p.release()
			break
		}
	}
	return nil
}

// ClientConnected has no context argument. Only a synchronous call from
// that callback may access the provisional socket. Other callers wait for
// the same success or failure, with their own cancellation budgets.
type dialRound struct {
	owner       int64
	provisional *peer
	done        chan struct{}
	err         error
}

func (i *invocation) connect(ctx context.Context, address string) (*peer, error) {
	var (
		b   = i.client.builder
		key = peerKey{owner: i.client.cli, plugins: i.plugins, service: i.service, address: address}
	)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p := b.acquirePeer(key); p != nil {
			return p, nil
		}
		round := &dialRound{owner: goid.Get(), done: make(chan struct{})}
		pending, loaded := b.dials.LoadOrStore(key, round)
		if !loaded {
			return b.openPeer(ctx, key, round)
		}
		active := pending.(*dialRound)
		if active.owner == round.owner || active.owner == i.caller {
			// A connection factory can reenter before there is a socket.
			if p := active.provisional; p != nil {
				if p.closed.Load() {
					return nil, cli.ErrShutdown
				}
				p.refs.Add(1)
				return p, nil
			}
			return b.openPeer(ctx, key, round)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-active.done:
			if active.err != nil {
				return nil, active.err
			}
		}
	}
}

func (b *Builder) openPeer(ctx context.Context, key peerKey, round *dialRound) (result *peer, err error) {
	defer func() {
		// A canceled leader does not consume a waiter's retry budget.
		if ctx.Err() == nil {
			round.err = err
		}
		b.dials.CompareAndDelete(key, round)
		close(round.done)
	}()
	if p := b.acquirePeer(key); p != nil {
		return p, nil
	}
	p := &peer{
		cache:  &b.peers,
		key:    key,
		opts:   b.dialOpts,
		done:   make(chan struct{}),
		writer: make(chan struct{}, 1),
	}
	if err = p.dial(ctx); err != nil {
		return nil, err
	}
	p.refs.Store(1)
	go p.readLoop()
	round.provisional = p
	_, err = key.plugins.DoClientConnected(p.conn)
	round.provisional = nil
	if err != nil {
		p.release()
		return nil, err
	}
	// A reentrant factory may have established another connection first.
	p.refs.Add(1)
	if _, loaded := b.peers.LoadOrStore(key, p); loaded {
		p.release()
	} else if d := key.plugins.discovery; d != nil && !d.contains(key.address) {
		p.retire()
	}
	if p.closed.Load() || p.writeFailed.Load() {
		p.retire()
		p.release()
		return nil, cli.ErrShutdown
	}
	if p.opts.Heartbeat && p.opts.HeartbeatInterval > 0 {
		go p.heartbeat()
	}
	return p, nil
}

func (p *peer) dial(ctx context.Context) error {
	var (
		err     error
		raw     net.Conn
		address = strings.TrimPrefix(p.key.address, "tcp@")
		d       = &net.Dialer{Timeout: p.opts.ConnectTimeout, KeepAlive: p.opts.TCPKeepAlivePeriod}
	)
	if p.opts.TLSConfig != nil {
		raw, err = (&tls.Dialer{NetDialer: d, Config: p.opts.TLSConfig}).DialContext(ctx, "tcp", address)
	} else {
		raw, err = d.DialContext(ctx, "tcp", address)
	}
	if err != nil {
		p.key.plugins.DoConnCreateFailed("due-rpcx-tcp", address)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	p.conn, err = p.key.plugins.DoConnCreated(raw)
	if err != nil || p.conn == nil {
		raw.Close()
		if err == nil {
			return errors.ErrInvalidArgument
		}
		return err
	}
	return nil
}
