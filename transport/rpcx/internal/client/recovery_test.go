package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
)

type halfClosed struct{ dials atomic.Int32 }

func (h *halfClosed) ConnCreated(conn net.Conn) (net.Conn, error) {
	if h.dials.Add(1) == 1 {
		return conn, conn.(*net.TCPConn).CloseWrite()
	}
	return conn, nil
}

func TestRedialAfterWriteFailure(t *testing.T) {
	var (
		p = newTestPeer(t, Options{FailMode: cli.Failtry})
		h = new(halfClosed)
	)
	p.client.cli.GetPlugins().Add(h)
	for range 2 {
		if err := <-p.call(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := h.dials.Load(); n != 2 {
		t.Fatal("expected exactly one replacement", n)
	}
}

type warmUp struct {
	p       *testPeer
	entered atomic.Bool
	err     error
}

func (w *warmUp) ClientConnected(conn net.Conn) (net.Conn, error) {
	if w.entered.CompareAndSwap(false, true) {
		ctx, cancel := context.WithTimeout(w.p.t.Context(), time.Second)
		defer cancel()
		w.err = w.p.client.Call(ctx, "Assets", "Warm", 1, nil)
	}
	return conn, nil
}

func TestConnectedReentry(t *testing.T) {
	var (
		c net.Conn
		p = newTestPeer(t, Options{FailMode: cli.Failfast})
		w = &warmUp{p: p}
	)
	p.client.cli.GetPlugins().Add(w)
	if err := <-p.call(t.Context(), nil); err != nil || w.err != nil {
		t.Fatal(err, w.err)
	}
	c = p.accept()
	if p.read(c).ServiceMethod != "Warm" || p.read(c).ServiceMethod != "Read" {
		t.Fatal("unexpected requests")
	}
}

func TestFailoverAfterHandshakeTimeout(t *testing.T) {
	var (
		reply  int
		done   <-chan error
		second *tls.Conn
		certs  = httptest.NewTLSServer(nil)
		roots  = x509.NewCertPool()
		p      = newTestPeer(t, Options{FailMode: cli.Failover})
		other  = newTestPeer(t, Options{})
		pick   = &alternatePeer{address: "tcp@" + other.listener.Addr().String()}
	)
	defer certs.Close()
	roots.AddCert(certs.Certificate())
	p.client.builder.dialOpts.TLSConfig = &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}
	p.client.builder.dialOpts.ConnectTimeout = 200 * time.Millisecond
	p.client.cli.GetPlugins().Add(pick)
	done = p.call(t.Context(), &reply)
	p.accept() // keep the first handshake pending
	second = tls.Server(other.accept(), certs.TLS.Clone())
	other.respond(second, other.read(second), 42)
	if err := <-done; err != nil || reply != 42 || pick.calls.Load() != 2 {
		t.Fatal("failed to reach healthy TLS peer", err, reply, pick.calls.Load())
	}
}

func TestRemovedPeerDrainsBeforeClose(t *testing.T) {
	var (
		msg       *protocol.Message
		conn      net.Conn
		done      <-chan error
		p         = newTestPeer(t, Options{FailMode: cli.Failfast})
		b         = p.client.builder
		instances = []*registry.ServiceInstance{{ID: "one", State: "work", Endpoint: "rpcx://" + p.listener.Addr().String()}}
		reply     int
		retired   *peer
	)
	b.updateInstances(instances)
	c, err := b.Build("direct://one")
	if err != nil {
		t.Fatal(err)
	}
	p.client = c
	done = p.call(t.Context(), &reply)
	conn = p.accept()
	msg = p.read(conn)
	b.peers.Range(func(_, v any) bool {
		retired = v.(*peer)
		return false
	})
	if retired == nil {
		t.Fatal("missing cached connection")
	}
	b.updateInstances(nil)
	if _, ok := b.peers.Load(retired.key); ok {
		t.Fatal("removed instance still cached")
	}
	p.respond(conn, msg, 42)
	if err := <-done; err != nil || reply != 42 {
		t.Fatal(reply, err)
	}
	if retired.refs.Load() != 0 || !retired.closed.Load() {
		t.Fatal("drained connection still open")
	}
}

func TestClosedPeerEvicted(t *testing.T) {
	var (
		conn net.Conn
		p    = newTestPeer(t, Options{FailMode: cli.Failfast})
		b    = p.client.builder
		old  *peer
	)
	if err := <-p.call(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	conn = p.accept()
	p.read(conn)
	b.peers.Range(func(_, v any) bool {
		old = v.(*peer)
		return false
	})
	if old == nil {
		t.Fatal("missing peer")
	}
	conn.Close()
	for {
		if _, ok := b.peers.Load(old.key); !ok {
			break
		}
		if time.Now().After(p.deadline) {
			t.Fatal("closed connection retained")
		}
		time.Sleep(time.Millisecond)
	}
	if err := <-p.call(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	old.retire()
	if v, ok := b.peers.Load(old.key); !ok || v == old {
		t.Fatal("late retirement evicted the replacement")
	}
}

type delayedPost struct {
	started chan struct{}
	resume  chan struct{}
	count   atomic.Int32
	cancel  context.CancelFunc
}

func (p *delayedPost) PostCall(_ context.Context, _, _ string, _, _ any, err error) error {
	if err == nil && p.count.Add(1) == 1 {
		close(p.started)
		<-p.resume
		p.cancel()
	}
	return nil
}

func TestBackupStopsBeforePostCall(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var (
		reply   int
		p       = newTestPeer(t, Options{FailMode: cli.Failbackup})
		hook    = &delayedPost{started: make(chan struct{}), resume: make(chan struct{}), cancel: cancel}
		release = sync.OnceFunc(func() { close(hook.resume) })
		done    <-chan error
		conn    net.Conn
	)
	defer release()
	p.client.builder.dialOpts.BackupLatency = 100 * time.Millisecond
	p.client.cli.GetPlugins().Add(hook)
	done = p.call(ctx, &reply)
	conn = p.accept()
	p.respond(conn, p.read(conn), 42)
	select {
	case <-hook.started:
	case <-time.After(time.Second):
		t.Fatal("post hook did not start")
	}
	if err := conn.SetReadDeadline(time.Now().Add(180 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("backup sent after successful response")
	} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
	release()
	if err := <-done; err != nil || reply != 42 || hook.count.Load() != 1 {
		t.Fatal(reply, err)
	}
}

func TestBackupDisconnectWaitsForPrimary(t *testing.T) {
	var (
		msg    *protocol.Message
		second net.Conn
		first  net.Conn
		done   <-chan error
		reply  int
		p      = newTestPeer(t, Options{FailMode: cli.Failbackup})
		other  = newTestPeer(t, Options{})
		pick   = &alternatePeer{address: "tcp@" + other.listener.Addr().String()}
	)
	p.client.cli.GetPlugins().Add(pick)
	done = p.call(t.Context(), &reply)
	first = p.accept()
	msg = p.read(first)
	second = other.accept()
	other.read(second)
	second.Close()
	select {
	case err := <-done:
		t.Fatal("abandoned primary", err)
	case <-time.After(50 * time.Millisecond):
	}
	p.respond(first, msg, 42)
	if err := <-done; err != nil || reply != 42 {
		t.Fatal(reply, err)
	}
}

type rejectFirst struct {
	count atomic.Int32
	delay time.Duration
}

func (p *rejectFirst) PreCall(context.Context, string, string, any) error {
	if p.count.Add(1) == 1 {
		time.Sleep(p.delay)
		return errors.ErrInvalidArgument
	}
	return nil
}

func TestLocalRejectionNeverRetried(t *testing.T) {
	for _, mode := range []cli.FailMode{cli.Failtry, cli.Failover, cli.Failbackup} {
		var (
			p      = newTestPeer(t, Options{FailMode: mode})
			plugin = new(rejectFirst)
		)
		if mode == cli.Failbackup {
			plugin.delay = 3 * p.client.builder.dialOpts.BackupLatency
		}
		p.client.cli.GetPlugins().Add(plugin)
		if err := <-p.call(t.Context(), nil); !errors.Is(err, errors.ErrInvalidArgument) || plugin.count.Load() != 1 {
			t.Fatal(mode, err, plugin.count.Load())
		}
	}
}

type observeContext struct {
	observed chan error
	post     context.Context
}

func (p *observeContext) PreCall(ctx context.Context, _, _ string, _ any) error {
	go func() {
		select {
		case <-ctx.Done():
			p.observed <- ctx.Err()
		case <-time.After(time.Second):
			p.observed <- nil
		}
	}()
	return nil
}

func (p *observeContext) PostCall(ctx context.Context, _, _ string, _, _ any, _ error) error {
	p.post = ctx
	return nil
}

func TestPluginContextLifetime(t *testing.T) {
	var (
		p      = newTestPeer(t, Options{FailMode: cli.Failfast})
		plugin = &observeContext{observed: make(chan error, 1)}
	)
	p.client.cli.GetPlugins().Add(plugin)
	if err := <-p.call(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := <-plugin.observed; !errors.Is(err, context.Canceled) || plugin.post.Err() == nil {
		t.Fatal("lost cancellation", err, plugin.post.Err())
	}
}

type editPayload struct{ rendezvous chan struct{} }

func (e editPayload) ClientBeforeEncode(msg *protocol.Message) error {
	if e.rendezvous != nil {
		select {
		case e.rendezvous <- struct{}{}:
		case <-e.rendezvous:
		case <-time.After(time.Second):
		}
	}
	msg.Payload[0]++
	return nil
}

func TestPayloadIsPrivatePerAttempt(t *testing.T) {
	for _, mode := range []cli.FailMode{cli.Failtry, cli.Failbackup} {
		var (
			second *protocol.Message
			first  *protocol.Message
			conn   net.Conn
			done   <-chan error
			edit   editPayload
			p      = newTestPeer(t, Options{FailMode: mode})
		)
		if mode == cli.Failbackup {
			edit.rendezvous = make(chan struct{})
		}
		p.client.cli.GetPlugins().Add(edit)
		done = p.call(t.Context(), new(int))
		conn = p.accept()
		first = p.read(conn)
		if mode == cli.Failtry {
			conn.Close()
			conn = p.accept()
		}
		second = p.read(conn)
		if first.Payload[0] != 2 || second.Payload[0] != 2 {
			t.Fatal(mode, first.Payload, second.Payload)
		}
		p.respond(conn, second, 42)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
