package client

import (
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/server"
)

type pausedEncode struct {
	count   atomic.Int32
	entered chan struct{}
	resume  chan struct{}
	exited  chan struct{}
}

func (h *pausedEncode) ClientBeforeEncode(*protocol.Message) error {
	if h.count.Add(1) == 1 {
		close(h.entered)
		<-h.resume
		close(h.exited)
	}
	return nil
}

func TestCanceledFrameNeverReachesWriter(t *testing.T) {
	for _, mode := range []cli.FailMode{cli.Failfast, cli.Failbackup} {
		var (
			reply   int
			p       = newTestPeer(t, Options{FailMode: mode})
			h       = &pausedEncode{entered: make(chan struct{}), resume: make(chan struct{}), exited: make(chan struct{})}
			release = sync.OnceFunc(func() { close(h.resume) })
		)
		defer release()
		p.client.cli.GetPlugins().Add(h)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := p.call(ctx, &reply)
		conn := p.accept()
		select {
		case <-h.entered:
		case <-time.After(time.Second):
			t.Fatal("before-encode callback did not start")
		}
		if mode == cli.Failfast {
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		} else {
			p.respond(conn, p.read(conn), 42)
			if err := <-done; err != nil || reply != 42 {
				t.Fatal(reply, err)
			}
		}
		release()
		<-h.exited
		if err := p.client.Call(t.Context(), "Assets", "Next", 1, nil); err != nil {
			t.Fatal(err)
		}
		if m := p.read(conn); m.ServiceMethod != "Next" {
			t.Fatal("late frame", m.ServiceMethod)
		}
		assertNoPending(t, p)
	}
}

type pendingApproval struct {
	entered chan struct{}
	resume  chan struct{}
}

func (h *pendingApproval) ClientConnected(conn net.Conn) (net.Conn, error) {
	close(h.entered)
	<-h.resume
	return conn, errors.ErrInvalidArgument
}

func TestConcurrentCallCannotUseUnapprovedConnection(t *testing.T) {
	var (
		p       = newTestPeer(t, Options{FailMode: cli.Failfast})
		h       = &pendingApproval{entered: make(chan struct{}), resume: make(chan struct{})}
		release = sync.OnceFunc(func() { close(h.resume) })
	)
	defer release()
	p.client.cli.GetPlugins().Add(h)
	first := p.call(t.Context(), nil)
	conn := p.accept()
	<-h.entered
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := <-p.call(ctx, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("used provisional connection", err)
	}
	release()
	if err := <-first; !errors.Is(err, errors.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil {
		t.Fatal("unexpected frame", n, err)
	}
}

func TestDialFailureSharedByWaiters(t *testing.T) {
	var (
		p = newTestPeer(t, Options{FailMode: cli.Failfast, CAFile: newCAFile(t), ServerName: "localhost"})
		b = p.client.builder
	)
	b.dialOpts.ConnectTimeout = 250 * time.Millisecond
	first := p.call(t.Context(), nil)
	p.accept()
	second := p.call(t.Context(), nil)
	third := p.call(t.Context(), nil)
	for _, done := range []<-chan error{first, second, third} {
		if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	if err := p.listener.SetDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if conn, err := p.listener.Accept(); err == nil {
		conn.Close()
		t.Fatal("waiter redialed after shared handshake failure")
	} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
}

func TestCanceledDialLeaderDoesNotCancelWaiter(t *testing.T) {
	var (
		p = newTestPeer(t, Options{FailMode: cli.Failfast, CAFile: newCAFile(t), ServerName: "localhost"})
		b = p.client.builder
	)
	b.dialOpts.ConnectTimeout = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := p.call(ctx, nil)
	p.accept()
	second := p.call(t.Context(), nil)
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	p.accept()
	if err := <-second; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

type slowRetirement struct {
	count   atomic.Int32
	entered chan struct{}
	resume  chan struct{}
}

func (h *slowRetirement) ClientConnectionClose(net.Conn) error {
	if h.count.Add(1) == 1 {
		close(h.entered)
		<-h.resume
	}
	return nil
}

func TestBackupStopsBeforeConnectionRelease(t *testing.T) {
	var (
		reply   int
		p       = newTestPeer(t, Options{FailMode: cli.Failbackup})
		other   = newTestPeer(t, Options{})
		b       = p.client.builder
		h       = &slowRetirement{entered: make(chan struct{}), resume: make(chan struct{})}
		release = sync.OnceFunc(func() { close(h.resume) })
		state   = func(target *testPeer) {
			b.updateInstances([]*registry.ServiceInstance{{ID: "one", State: "work", Endpoint: "rpcx://" + target.listener.Addr().String()}})
		}
	)
	defer release()
	b.dialOpts.BackupLatency = 120 * time.Millisecond
	state(p)
	client, err := b.Build("direct://one")
	if err != nil {
		t.Fatal(err)
	}
	p.client = client
	client.cli.GetPlugins().Add(h)
	done := p.call(t.Context(), &reply)
	conn := p.accept()
	msg := p.read(conn)
	state(other)
	p.respond(conn, msg, 42)
	select {
	case <-h.entered:
	case <-time.After(time.Second):
		t.Fatal("retired socket did not close")
	}
	if err := other.listener.SetDeadline(time.Now().Add(200 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if c, err := other.listener.Accept(); err == nil {
		c.Close()
		t.Fatal("backup started after primary succeeded")
	} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil || reply != 42 {
		t.Fatal(err, reply)
	}
}

// A pipe with no reader deterministically stalls the first write.
type blockedSocket struct {
	net.Conn
	entered chan struct{}
	exited  chan struct{}
}

func (c *blockedSocket) Write(data []byte) (int, error) {
	close(c.entered)
	defer close(c.exited)
	return c.Conn.Write(data)
}

func TestBlockedWriteAndQueuedCancellation(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	var (
		conn = &blockedSocket{Conn: client, entered: make(chan struct{}), exited: make(chan struct{})}
		p    = &peer{conn: conn, cache: new(sync.Map), writer: make(chan struct{}, 1), done: make(chan struct{}), key: peerKey{plugins: &routingPlugins{PluginContainer: cli.NewPluginContainer()}}}
		done = make(chan response, 1)
		msg  = protocol.NewMessage()
	)
	defer p.shutdown(cli.ErrShutdown)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { done <- p.exchange(ctx, msg, new(int)) }()
	<-conn.entered
	queued, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if err := p.write(queued, protocol.NewMessage()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	select {
	case <-conn.exited:
		t.Fatal("queued deadline interrupted another writer")
	default:
	}
	cancel()
	select {
	case <-conn.exited:
	case <-time.After(time.Second):
		t.Fatal("canceled write still blocked")
	}
	if r := <-done; r.err == nil || !p.closed.Load() {
		t.Fatal("unusable socket retained", r.err)
	}
	if p.take(msg.Seq()) != nil {
		t.Fatal("pending call retained")
	}
}

type disconnectWriter struct {
	net.Conn
	entered chan struct{}
	closed  chan struct{}
	resume  chan struct{}
}

func (c *disconnectWriter) ConnCreated(conn net.Conn) (net.Conn, error) { c.Conn = conn; return c, nil }
func (c *disconnectWriter) ClientConnectionClose(net.Conn) error        { close(c.closed); return nil }
func (c *disconnectWriter) Write([]byte) (int, error) {
	close(c.entered)
	<-c.resume
	return 0, net.ErrClosed
}

func TestDisconnectAndWriteFailureCompleteOnce(t *testing.T) {
	var (
		p       = newTestPeer(t, Options{FailMode: cli.Failfast})
		h       = &disconnectWriter{entered: make(chan struct{}), closed: make(chan struct{}), resume: make(chan struct{})}
		release = sync.OnceFunc(func() { close(h.resume) })
	)
	defer release()
	p.client.cli.GetPlugins().Add(h)
	done := p.call(t.Context(), new(int))
	conn := p.accept()
	<-h.entered
	conn.Close()
	select {
	case <-h.closed:
	case <-time.After(time.Second):
		t.Fatal("reader missed disconnect")
	}
	release()
	if err := <-done; !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("disconnect overwritten", err)
	}
}

type denyBackup struct {
	count  atomic.Int32
	denied chan struct{}
}

func (h *denyBackup) ClientBeforeEncode(*protocol.Message) error {
	if h.count.Add(1) == 2 {
		close(h.denied)
		return errors.ErrInvalidArgument
	}
	return nil
}

func TestBackupRejectionPreservesPrimary(t *testing.T) {
	var (
		reply int
		p     = newTestPeer(t, Options{FailMode: cli.Failbackup})
		hook  = &denyBackup{denied: make(chan struct{})}
	)
	p.client.cli.GetPlugins().Add(hook)
	done := p.call(t.Context(), &reply)
	conn := p.accept()
	msg := p.read(conn)
	select {
	case <-hook.denied:
	case <-time.After(time.Second):
		t.Fatal("backup not attempted")
	}
	select {
	case err := <-done:
		t.Fatal("rejected backup canceled primary", err)
	case <-time.After(30 * time.Millisecond):
	}
	p.respond(conn, msg, 42)
	if err := <-done; err != nil || reply != 42 {
		t.Fatal(reply, err)
	}
}

type echoProvider struct{}

func (*echoProvider) Echo(_ context.Context, arg *string, reply *string) error {
	*reply = *arg
	return nil
}

func TestRPCXWireCompatibility(t *testing.T) {
	var (
		reply   string
		p       = newTestPeer(t, Options{FailMode: cli.Failfast})
		s       = server.NewServer()
		done    = make(chan error, 1)
		payload = strings.Repeat("rpcx", 1024)
	)
	if err := s.RegisterName("Assets", new(echoProvider), ""); err != nil {
		t.Fatal(err)
	}
	go func() { done <- s.ServeListener("tcp", p.listener) }()
	<-s.Started
	defer func() {
		p.client.builder.Close()
		s.Close()
		<-done
	}()
	ctx, cancel := context.WithDeadline(t.Context(), p.deadline)
	defer cancel()
	if err := p.client.Call(ctx, "Assets", "Echo", &payload, &reply); err != nil || reply != payload {
		t.Fatal("Due Call", err, len(reply))
	}
	reply = ""
	if err := p.client.cli.Call(ctx, "Assets", "Echo", &payload, &reply); err != nil || reply != payload {
		t.Fatal("native Call", err, len(reply))
	}
}

func TestFailedWritePreservesEarlierResponse(t *testing.T) {
	var (
		reply int
		old   *peer
		p     = newTestPeer(t, Options{FailMode: cli.Failfast})
		done  = p.call(t.Context(), &reply)
		conn  = p.accept()
		msg   = p.read(conn)
	)
	p.client.builder.peers.Range(func(_, v any) bool {
		old = v.(*peer)
		return false
	})
	if old == nil {
		t.Fatal("missing active connection")
	}
	if err := old.conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := <-p.call(t.Context(), nil); err == nil {
		t.Fatal("write to half-closed socket succeeded")
	}
	if _, ok := p.client.builder.peers.Load(old.key); ok {
		t.Fatal("broken writer still cached")
	}
	p.respond(conn, msg, 42)
	if err := <-done; err != nil || reply != 42 {
		t.Fatal("earlier response lost", err, reply)
	}
	if !old.closed.Load() {
		t.Fatal("retired connection still open")
	}
}
