package client

import (
	"context"
	"crypto/tls"
	"net"
	"strings"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
)

// Keep OneClient's discovery, auth, selectors and user selection plugins.
// In v1.9.4 an empty selection stops Go before it opens a socket. Only Due
// requests capture the selection here. Native calls keep the SDK's own pool.
type routingPlugins struct {
	cli.PluginContainer
	guard *registrationGuard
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
	plugins = &routingPlugins{PluginContainer: container, guard: newRegistrationGuard()}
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

func (p *routingPlugins) DoClientBeforeEncode(msg *protocol.Message) error {
	if err := p.guard.ClientBeforeEncode(msg); err != nil {
		return err
	}
	return p.PluginContainer.DoClientBeforeEncode(msg)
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

// Serialize only connection establishment. A caller waiting for another
// dial can leave on its own deadline without canceling the other request.
type peer struct {
	gate chan struct{}
	conn *cli.Client
}

func (c *Client) connect(ctx context.Context, service, address string, plugins *routingPlugins) (*cli.Client, error) {
	var (
		slot *peer
		key  = peerKey{owner: c.cli, plugins: plugins, service: service, address: address}
	)
	value, ok := c.builder.peers.Load(key)
	if !ok {
		value, _ = c.builder.peers.LoadOrStore(key, &peer{gate: make(chan struct{}, 1)})
	}
	slot = value.(*peer)
	select {
	case slot.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-slot.gate }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conn := slot.conn; conn != nil && !conn.IsShutdown() && !conn.IsClosing() {
		return conn, nil
	}
	slot.conn = nil
	conn, err := dial(ctx, address, c.builder.dialOpts, plugins)
	if err != nil {
		return nil, err
	}
	slot.conn = conn
	return conn, nil
}

// RPCX's built-in TCP factory accepts only a fixed timeout. Register a
// separate network once, leaving native TCP and other SDK users untouched.
const dueTCP = "due-rpcx-tcp"

type dialPlugins struct {
	cli.PluginContainer
	dial func(string) (net.Conn, error)
}

func init() {
	cli.ConnFactories[dueTCP] = func(c *cli.Client, _, address string) (net.Conn, error) {
		p, ok := c.Plugins.(*dialPlugins)
		if !ok || p.dial == nil {
			return nil, errors.ErrInvalidArgument
		}
		return p.dial(address)
	}
}

// Use the single-connection client directly. XClient's registration and
// removal of ServerMessageChan race its reader even for a nil channel.
func dial(ctx context.Context, address string, opts cli.Option, plugins *routingPlugins) (*cli.Client, error) {
	var (
		err   error
		raw   net.Conn
		conn  = cli.NewClient(opts)
		hooks = &dialPlugins{PluginContainer: plugins}
	)
	address = strings.TrimPrefix(address, "tcp@")
	hooks.dial = func(addr string) (net.Conn, error) {
		var (
			err error
			d   = &net.Dialer{Timeout: opts.ConnectTimeout, KeepAlive: opts.TCPKeepAlivePeriod}
		)
		if opts.TLSConfig != nil {
			raw, err = (&tls.Dialer{NetDialer: d, Config: opts.TLSConfig}).DialContext(ctx, "tcp", addr)
		} else {
			raw, err = d.DialContext(ctx, "tcp", addr)
		}
		return raw, err
	}
	conn.Plugins = hooks
	err = conn.Connect(dueTCP, address)
	hooks.dial = nil // a cached client must never retain its first caller
	if err != nil {
		if raw != nil {
			raw.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if _, err := plugins.DoClientConnected(conn.GetConn()); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}
