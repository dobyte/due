package quic

import (
	"context"
	"crypto/tls"
	"net"
	"sync"
	"sync/atomic"

	innernet "github.com/dobyte/due/v2/core/net"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/network"
	"github.com/quic-go/quic-go"
)

type serverRun struct {
	ctx      context.Context
	cancel   context.CancelFunc
	listener *quic.Listener
	conn     net.PacketConn
	manager  *serverConnMgr
	done     chan struct{}
	stopping bool
}

type server struct {
	opts              *serverOptions
	id                atomic.Int64
	mu                sync.Mutex
	run               *serverRun
	startHandler      network.StartHandler
	stopHandler       network.CloseHandler
	connectHandler    network.ConnectHandler
	disconnectHandler network.DisconnectHandler
	receiveHandler    network.ReceiveHandler
	handshakeHandler  network.HandshakeHandler
	heartbeatHandler  network.HeartbeatHandler
}

var _ network.Server = (*server)(nil)

// NewServer returns a new QUIC server.
//
// Every hook must be registered before starting.
func NewServer(opts ...ServerOption) network.Server {
	o := defaultServerOptions()
	for _, opt := range opts {
		opt(o)
	}
	return &server{opts: o}
}

// Addr returns the listen address.
//
// Once the server has started it returns the actual address of the listener; before that it
// returns the configured address.
func (s *server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run != nil {
		return s.run.listener.Addr().String()
	}
	return s.opts.addr
}

// Start starts the server.
//
// Each call opens a fresh server lifecycle, so the server can be started again after Stop has
// completed.
func (s *server) Start() error {
	s.mu.Lock()
	if s.run != nil {
		s.mu.Unlock()
		return errors.ErrIllegalOperation
	}
	cert, err := tls.LoadX509KeyPair(s.opts.certFile, s.opts.keyFile)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	network := innernet.ListenNetwork("udp", s.opts.addr)
	addr, err := net.ResolveUDPAddr(network, s.opts.addr)
	if err != nil {
		s.mu.Unlock()
		return err
	}

	conn, err := net.ListenUDP(network, addr)
	if err != nil {
		s.mu.Unlock()
		return err
	}

	config := transportConfig(s.opts.heartbeatInterval)
	config.HandshakeIdleTimeout = s.opts.handshakeTimeout
	ln, err := quic.Listen(conn, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{alpn}}, config)
	if err != nil {
		_ = conn.Close()
		s.mu.Unlock()
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &serverRun{ctx: ctx, cancel: cancel, listener: ln, conn: conn, manager: newServerConnMgr(s), done: make(chan struct{})}
	s.run = r
	s.mu.Unlock()
	go s.serve(r)
	if s.startHandler != nil {
		s.startHandler()
	}
	return nil
}

// Stop stops the server.
//
// It stops accepting new connections, closes pending as well as active transport connections and
// waits for the stop hook to finish. It must not be called synchronously from a network callback,
// because the callback runs on the connection read goroutine that Stop waits for; call it from
// another goroutine instead.
func (s *server) Stop() error {
	s.mu.Lock()
	r := s.run
	if r == nil || r.stopping {
		s.mu.Unlock()
		return errors.ErrIllegalOperation
	}
	r.stopping = true
	r.cancel()
	s.mu.Unlock()
	err := r.listener.Close()
	r.manager.close()
	<-r.done
	return err
}

func (s *server) serve(r *serverRun) {
	var pending sync.WaitGroup
	for {
		// Listener.Close rejects in-flight handshakes and unblocks Accept after
		// queued connections drain. Canceling Accept could strand those peers
		// outside the manager when the UDP socket closes.
		qc, err := r.listener.Accept(context.Background())
		if err != nil {
			if r.ctx.Err() == nil {
				log.Warnf("quic accept error: %v", err)
			}
			break
		}
		if r.ctx.Err() != nil {
			_ = qc.CloseWithError(0, "server stopped")
			continue
		}
		id, ok := r.manager.reserve(qc)
		if !ok {
			if r.manager.closed.Load() {
				log.Debugf("connection reserve failed: server is closing")
			} else {
				log.Errorf("connection reserve failed: connection limit reached")
			}
			_ = qc.CloseWithError(0, "connection limit reached")
			continue
		}
		pending.Go(func() { s.handleConn(r, id, qc) })
	}
	r.cancel()
	_ = r.listener.Close()
	r.manager.close()
	pending.Wait()
	// quic.Listen does not take ownership of the packet connection, so close it after all
	// connections have been drained.
	_ = r.conn.Close()

	// Keep this run visible until OnStop completes. A recursive Stop sees
	// stopping and returns immediately, and Start cannot overlap the hook.
	s.mu.Lock()
	r.stopping = true
	s.mu.Unlock()
	if s.stopHandler != nil {
		s.stopHandler()
	}

	s.mu.Lock()
	s.run = nil
	close(r.done)
	s.mu.Unlock()
}

func (s *server) handleConn(r *serverRun, id int64, qc *quic.Conn) {
	ctx, cancel := context.WithTimeout(r.ctx, s.opts.handshakeTimeout)
	defer cancel()
	stream, err := qc.AcceptStream(ctx)
	if err != nil {
		_ = qc.CloseWithError(0, "stream accept failed")
		r.manager.remove(id)
		return
	}
	if r.manager.allocateConn(id, qc, stream) == nil {
		log.Debugf("connection allocate failed: server is closing")
		_ = qc.CloseWithError(0, "server stopped")
		r.manager.remove(id)
		return
	}
}

// Protocol returns the protocol name.
func (s *server) Protocol() string { return protocol }

// OnStart registers h to be invoked when the server starts.
//
// It must be registered before Start; registering it afterwards races with Start.
func (s *server) OnStart(h network.StartHandler) { s.startHandler = h }

// OnStop registers h to be invoked when the server stops.
//
// It must be registered before Start; registering it afterwards races with Start.
func (s *server) OnStop(h network.CloseHandler) { s.stopHandler = h }

// OnConnect registers h to be invoked when a connection is opened.
//
// It must be registered before Start; registering it afterwards races with Start.
func (s *server) OnConnect(h network.ConnectHandler) { s.connectHandler = h }

// OnDisconnect registers h to be invoked when a connection is closed.
//
// It must be registered before Start; registering it afterwards races with Start.
func (s *server) OnDisconnect(h network.DisconnectHandler) { s.disconnectHandler = h }

// OnReceive registers h to be invoked when a message is received.
//
// It must be registered before Start; registering it afterwards races with Start. The handler owns
// every received buffer.
func (s *server) OnReceive(h network.ReceiveHandler) { s.receiveHandler = h }

// OnHandshake registers h to be invoked when a handshake frame is received.
//
// It must be registered before Start; registering it afterwards races with Start.
func (s *server) OnHandshake(h network.HandshakeHandler) { s.handshakeHandler = h }

// OnHeartbeat registers h to be invoked on a connection heartbeat.
//
// It must be registered before Start; registering it afterwards races with Start.
func (s *server) OnHeartbeat(h network.HeartbeatHandler) { s.heartbeatHandler = h }
