package server

import (
	"context"
	"net"
	"strconv"
	"sync"
	"time"

	xnet "github.com/dobyte/due/v2/core/net"
	"google.golang.org/grpc/stats"
)

// listener keeps ownership of accepted sockets even before gRPC finishes a
// handshake. gRPC's GracefulStop closes the listener but drains those sockets.
type listener struct {
	net.Listener
	mu     sync.Mutex
	active map[*trackedConn]struct{}
	// Only needed when native ServerOptions may install dispatching credentials.
	handshakes map[*net.TCPAddr]*trackedConn
}

type trackedConn struct {
	*net.TCPConn
	owner       *listener
	established bool
}

// Bind once, then derive the advertised endpoint from the assigned port.
// Preserve the configured hostname and wildcard address in Addr().
func listen(addr string, expose bool) (*listener, string, string, error) {
	if addr == "" {
		addr = ":0"
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, "", "", err
	}
	ln, err := net.Listen(xnet.ListenNetwork("tcp", addr), addr)
	if err != nil {
		return nil, "", "", err
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	bound, advertised, err := xnet.ParseAddr(net.JoinHostPort(host, port), expose)
	if err != nil {
		_ = ln.Close()
		return nil, "", "", err
	}
	return &listener{Listener: ln, active: make(map[*trackedConn]struct{})}, bound, advertised, nil
}

func (l *listener) Accept() (net.Conn, error) {
	raw, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	conn := &trackedConn{TCPConn: raw.(*net.TCPConn), owner: l}
	l.mu.Lock()
	if l.active == nil {
		l.mu.Unlock()
		_ = raw.Close()
		return nil, net.ErrClosed
	}
	l.active[conn] = struct{}{}
	if l.handshakes != nil {
		l.handshakes[conn.RemoteAddr().(*net.TCPAddr)] = conn
	}
	l.mu.Unlock()
	return conn, nil
}

// grpc-go clears the handshake deadline after newHTTP2Transport returns,
// including when credentials return ErrConnDispatched. Only TagConn confirms
// that gRPC actually owns a transport. Do not abort an unclaimed socket.
func (c *trackedConn) SetDeadline(t time.Time) error {
	if t.IsZero() {
		c.owner.mu.Lock()
		if c.owner.handshakes != nil && !c.established {
			delete(c.owner.active, c)
		}
		c.owner.mu.Unlock()
	}
	return c.TCPConn.SetDeadline(t)
}

// connectionTracker observes successful gRPC handshakes without inspecting
// opaque grpc.ServerOptions or changing credentials supplied by the caller.
type connectionTracker struct {
	listener *listener
}

func (h *connectionTracker) TagConn(ctx context.Context, info *stats.ConnTagInfo) context.Context {
	remote, ok := info.RemoteAddr.(*net.TCPAddr)
	if !ok {
		return ctx
	}
	var (
		c *trackedConn
		l = h.listener
	)
	l.mu.Lock()
	c = l.handshakes[remote]
	if c != nil {
		delete(l.handshakes, remote)
		c.established = true
		if l.active != nil {
			l.active[c] = struct{}{}
			c = nil
		}
	}
	l.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
	return ctx
}

func (*connectionTracker) HandleConn(context.Context, stats.ConnStats) {}
func (*connectionTracker) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}
func (*connectionTracker) HandleRPC(context.Context, stats.RPCStats) {}

func (c *trackedConn) Close() error {
	c.owner.mu.Lock()
	delete(c.owner.active, c)
	delete(c.owner.handshakes, c.RemoteAddr().(*net.TCPAddr))
	c.owner.mu.Unlock()
	return c.TCPConn.Close()
}

func (l *listener) abort() {
	l.mu.Lock()
	active := l.active
	l.active = nil
	l.mu.Unlock()
	// Detaching the map also covers an Accept racing with the deadline.
	for c := range active {
		_ = c.Close()
	}
}
