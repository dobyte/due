package server

import (
	"net"
	"strconv"
	"sync"

	xnet "github.com/dobyte/due/v2/core/net"
	"google.golang.org/grpc/credentials"
)

// listener keeps ownership of accepted sockets even before gRPC finishes a
// handshake. gRPC's GracefulStop closes the listener but drains those sockets.
type listener struct {
	net.Listener
	mu     sync.Mutex
	active map[*trackedConn]struct{}
}

type trackedConn struct {
	*net.TCPConn
	owner *listener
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
	l.mu.Unlock()
	return conn, nil
}

// Track the raw socket, regardless of the wrapper or peer address returned
// by the credentials. Only an explicit dispatch transfers ownership.
type trackingCredentials struct {
	credentials.TransportCredentials
}

func (c trackingCredentials) Clone() credentials.TransportCredentials {
	return trackingCredentials{c.TransportCredentials.Clone()}
}

func (c trackingCredentials) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, info, err := c.TransportCredentials.ServerHandshake(raw)
	if err == credentials.ErrConnDispatched {
		if tracked, ok := raw.(*trackedConn); ok {
			tracked.release()
		}
	}
	return conn, info, err
}

func (c *trackedConn) release() {
	c.owner.mu.Lock()
	delete(c.owner.active, c)
	c.owner.mu.Unlock()
}

func (c *trackedConn) Close() error {
	c.release()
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
