package drpc

import (
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
)

// Hold the last batch after its marker has left the queue, before socket I/O.
type heldFrame struct {
	buffer.Buffer
	started chan struct{}
	resume  chan struct{}
}

func (f *heldFrame) VisitBytes(visit func([]byte) bool) bool {
	close(f.started)
	<-f.resume
	return f.Buffer.VisitBytes(visit)
}

func TestClientDrainWaitsForFinalWrite(t *testing.T) {
	for _, name := range []string{"success", "closed"} {
		t.Run(name, func(t *testing.T) {
			conn, peer := newTCPPair(t)
			var (
				c     = newClientConn(&Client{opts: &ClientOptions{}})
				s     = &session{conn: conn}
				frame = &heldFrame{buffer.NewBytes([]byte("last")), make(chan struct{}), make(chan struct{})}
				end   = &drainSignal{done: make(chan error, 1)}
				wrote = make(chan error, 1)
			)
			defer c.destroy()
			if err := c.enqueue(t.Context(), end); err != nil {
				t.Fatal(err)
			}
			go func() { wrote <- c.doBatchWrite(s, frame) }()
			select {
			case <-frame.started:
			case <-time.After(3 * time.Second):
				close(frame.resume)
				t.Fatal("writer stalled before collecting the batch")
			}
			fail := name == "closed"
			if fail {
				_ = conn.Close()
			}
			select {
			case err := <-end.done:
				t.Errorf("drain finished before write: %v", err)
			default:
			}
			close(frame.resume)
			writeErr := <-wrote
			select {
			case err := <-end.done:
				if err != writeErr || (err != nil) != fail {
					t.Fatalf("drain = %v, write = %v", err, writeErr)
				}
			default:
				t.Fatal("writer did not acknowledge the final batch")
			}
			if !fail {
				data := make([]byte, 4)
				_ = peer.SetReadDeadline(time.Now().Add(time.Second))
				if _, err := io.ReadFull(peer, data); err != nil || string(data) != "last" {
					t.Fatalf("received %q, err = %v", data, err)
				}
			}
		})
	}
}

func TestClientDrainSharedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			cli   = &Client{opts: &ClientOptions{WriteTimeout: 10 * time.Millisecond}}
			full  = newClientConn(cli)
			idle  = newClientConn(cli)
			start = time.Now()
		)
		cli.conns = []*ClientConn{full, idle}
		defer cli.Close()
		for _, c := range cli.conns {
			s := &session{}
			s.ctx, s.cancel = context.WithCancel(t.Context())
			c.session.Store(s)
			c.state.Store(connOpened)
		}
		for range cap(full.queue.Read()) {
			if err := full.queue.Write(buffer.NewBytes([]byte("busy"))); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := cli.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Fatalf("err = %v, elapsed = %s", err, time.Since(start))
		}
		// The full connection cannot prevent the second writer from receiving
		// its marker. A late completion must not block on the departed waiter.
		select {
		case end := <-idle.queue.Read():
			if err := idle.doBatchWrite(idle.session.Load(), end); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("second connection was not drained concurrently")
		}
	})
}

func TestClientDrainRejectsStaleSession(t *testing.T) {
	for _, mode := range []string{"canceled", "replaced"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, c := newIdleClientConn()
				defer c.destroy()
				var (
					s    = &session{}
					done = make(chan error, 1)
				)
				s.ctx, s.cancel = context.WithCancel(t.Context())
				defer s.cancel()
				c.session.Store(s)
				c.state.Store(connOpened)
				go func() { done <- c.drain(t.Context()) }()
				end := <-c.queue.Read()
				if mode == "canceled" {
					s.cancel()
					synctest.Wait()
				} else {
					c.session.Store(nil)
				}
				finishBatch(end, nil)
				if err := <-done; !errors.Is(err, errors.ErrConnectionClosed) {
					t.Fatalf("accepted stale writer acknowledgement: %v", err)
				}
			})
		})
	}
}

func TestClientWriteFailureReconnects(t *testing.T) {
	server, err := NewServer(&ServerOptions{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	cli, err := NewClient(server.ListenAddr(), &ClientOptions{ID: "gate", Kind: cluster.Gate, DialTimeout: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	conn, _ := newTCPPair(t)
	var (
		c   = newClientConn(cli)
		old = &session{conn: conn, writerDone: make(chan struct{})}
		// Use an unpooled buffer so the handshake cannot reuse it before the release check.
		frame  = &heldFrame{buffer.NewBytes([]byte("failed write")), make(chan struct{}), make(chan struct{})}
		resume = sync.OnceFunc(func() { close(frame.resume) })
		done   = make(chan struct{})
	)
	cli.conns = []*ClientConn{c}
	old.ctx, old.cancel = context.WithCancel(t.Context())
	defer old.cancel()
	defer resume()
	c.session.Store(old)
	c.state.Store(connOpened)
	if err := c.queue.Write(frame); err != nil {
		t.Fatal(err)
	}
	go func() {
		c.write(old)
		close(done)
	}()
	// Fail this specific batch after dequeue, even if a heartbeat was sent
	// first. No reader runs on this socket, so only the writer can retry.
	select {
	case <-frame.started:
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not start collecting the batch")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	resume()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("writer stalled during reconnect")
	}
	if current := c.session.Load(); current == nil || current == old || old.ctx.Err() == nil || frame.Len() != 0 {
		t.Fatal("failed write did not release its frame and replace the session")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := cli.Drain(ctx); err != nil {
		t.Fatalf("replacement writer failed to drain: %v", err)
	}
}

// Pause a successful old write during buffer release, when it could still
// return to the queue even though the reader has detected a disconnect.
type heldRelease struct {
	buffer.Buffer
	started chan struct{}
	resume  chan struct{}
}

func (f *heldRelease) Release() {
	close(f.started)
	<-f.resume
	f.Buffer.Release()
}

func TestClientReconnectWaitsForWriter(t *testing.T) {
	server, err := NewServer(&ServerOptions{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan struct{}, 1)
	server.RegisterHandler(route.Trigger, func(_ *ServerConn, _ uint64, buf *buffer.Bytes) error {
		buf.Release()
		received <- struct{}{}
		return nil
	})
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	cli, err := NewClient(server.ListenAddr(), &ClientOptions{
		ID: "gate", Kind: cluster.Gate, ConnNum: 1, DialTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := cli.Establish(ctx); err != nil {
		t.Fatal(err)
	}
	var (
		c      = cli.conns[0]
		old    = c.session.Load()
		frame  = &heldRelease{protocol.EncodeGetStateReqFrame(1), make(chan struct{}), make(chan struct{})}
		resume = sync.OnceFunc(func() { close(frame.resume) })
	)
	defer resume()
	if err := cli.Push(ctx, frame); err != nil {
		t.Fatal(err)
	}
	select {
	case <-frame.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The read loop initiates a real redial while the writer holds a batch.
	_ = old.conn.Close()
	select {
	case <-old.ctx.Done():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-time.After(20 * time.Millisecond):
		if c.session.Load() != old || c.state.Load() != connHanged {
			t.Fatal("replacement session published while the old writer owns the queue")
		}
	case <-old.writerDone:
		t.Fatal("writer reported completion while still blocked")
	}
	resume()
	if err := cli.Push(ctx, protocol.EncodeTriggerReqFrame(0, cluster.Disconnect, 1, 100), 1); err != nil {
		t.Fatal(err)
	}
	if err := cli.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal("replacement connection lost its final trigger")
	}
}

func TestClientBatchWriteReuse(t *testing.T) {
	conn, peer := newTCPPair(t)
	var (
		c       = newClientConn(&Client{opts: &ClientOptions{}})
		backing = make(net.Buffers, 8)
		s       = &session{conn: conn, netBuffers: backing[:0]}
		got     = make([]byte, 3)
	)
	if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		var (
			first = buffer.NewBytes([]byte("a"))
			parts = buffer.NewNocopyBuffer([]byte("b"), []byte("c"))
		)
		if err := c.queue.Write(parts); err != nil {
			t.Fatal(err)
		}
		if err := c.doBatchWrite(s, first); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(peer, got); err != nil || string(got) != "abc" {
			t.Fatalf("received %q, err = %v", got, err)
		}
		if first.Len() != 0 || parts.Len() != 0 || cap(s.netBuffers) != len(backing) {
			t.Fatal("lost batch storage or failed to release buffers")
		}
	}

	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.doBatchWrite(s, buffer.NewBytes([]byte("closed"))); err == nil {
		t.Fatal("closed connection write succeeded")
	}
	if len(s.netBuffers) != 0 || cap(s.netBuffers) != len(backing) || &s.netBuffers[:1][0] != &backing[0] {
		t.Fatal("lost batch storage on error")
	}
	for _, p := range backing {
		if p != nil {
			t.Fatal("retained byte slice")
		}
	}
	for _, buf := range s.dueBuffers[:cap(s.dueBuffers)] {
		if buf != nil {
			t.Fatal("retained buffer")
		}
	}
}

type discardBatchConn struct{ net.Conn }

func (discardBatchConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestServerBatchStopsCollectingOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var (
		c     = &ServerConn{ctx: ctx, svr: &Server{opts: &ServerOptions{}}, queue: queue.NewQueue[buffer.Buffer](1, 0)}
		first = buffer.NewBytes([]byte("first"))
		next  = buffer.NewBytes([]byte("next"))
	)
	defer c.queue.Close()
	if err := c.queue.Write(next); err != nil {
		t.Fatal(err)
	}
	c.doBatchWrite(discardBatchConn{}, first)
	if first.Len() != 0 || len(c.queue.Read()) != 1 {
		t.Fatal("canceled batch must release only the frame already received")
	}
	(<-c.queue.Read()).Release()
}

func BenchmarkBatchWrite(b *testing.B) {
	for _, size := range []int{1, 4, 16, maxBatchWriteNum} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			ctx, cancel := context.WithCancel(b.Context())
			defer cancel()
			var (
				c    = &ServerConn{ctx: ctx, svr: &Server{opts: &ServerOptions{}}}
				buf  = buffer.NewBytes(make([]byte, 4096), true)
				conn = &discardBatchConn{}
			)
			c.queue = queue.NewQueue[buffer.Buffer](maxBatchWriteNum, 0)
			b.ReportAllocs()
			for b.Loop() {
				for range size - 1 {
					if err := c.queue.Write(buf); err != nil {
						b.Fatal(err)
					}
				}
				c.doBatchWrite(conn, buf)
			}
		})
	}
}

func TestBatchSegmentRetention(t *testing.T) {
	const limit = 4 * maxBatchWriteNum
	var (
		conn = &discardBatchConn{}
		dst  = make(net.Buffers, limit, limit+1)
		part = []byte("x")
	)
	for i := range dst {
		dst[i] = part
	}
	if err := writeBatch(&dst, conn); err != nil {
		t.Fatal(err)
	}
	if len(dst) != 0 || cap(dst) != limit {
		t.Fatalf("capacity after rounded growth = %d", cap(dst))
	}
	backing := &dst[:1][0]
	for range limit {
		dst = append(dst, part)
	}
	if err := writeBatch(&dst, conn); err != nil {
		t.Fatal(err)
	}
	if cap(dst) != limit || &dst[:1][0] != backing {
		t.Fatal("batch backing array not reused")
	}
	for range limit + 1 {
		dst = append(dst, part)
	}
	if err := writeBatch(&dst, conn); err != nil {
		t.Fatal(err)
	}
	if dst != nil {
		t.Fatal("oversized batch retained")
	}
}

func BenchmarkBatchSegments(b *testing.B) {
	var (
		dst   net.Buffers
		conn  = &discardBatchConn{}
		parts = buffer.NewNocopyBuffer()
		batch = []buffer.Buffer{parts}
	)
	for range 4 * maxBatchWriteNum {
		parts.Mount([]byte("x"))
	}
	defer parts.Release()
	b.ReportAllocs()
	for b.Loop() {
		collectBatch(&dst, batch)
		if err := writeBatch(&dst, conn); err != nil {
			b.Fatal(err)
		}
	}
}

func TestSharedPushFrameOwnership(t *testing.T) {
	conn, peer := newTCPPair(t)
	_, c := newIdleClientConn()
	var (
		s       = &session{conn: conn}
		payload = []byte("shared")
		body    = buffer.NewBytes(payload)
		want    = protocol.EncodePushReq(1, cluster.User, 42, true, buffer.NewBytes(payload))
		got     = make([]byte, want.Len())
		frame   = func() buffer.Buffer { return protocol.EncodePushFrame(1, cluster.User, 42, true, body) }
	)
	defer want.Release()
	c.state.Store(connOpened)
	// One release per attempt plus the caller's reference for a retry.
	body.Delay(5)
	if err := c.doBatchWrite(s, frame()); err != nil {
		t.Fatal(err)
	}
	if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(peer, got); err != nil || !bytes.Equal(got, want.Bytes()) {
		t.Fatal("incorrect push frame", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.doBatchWrite(s, frame()); err == nil {
		t.Fatal("closed socket accepted write")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.call(ctx, 2, frame()); err != context.Canceled {
		t.Fatal("expected rejected write", err)
	}
	if err := c.push(t.Context(), frame()); err != nil {
		t.Fatal(err)
	}
	c.destroy()
	if !bytes.Equal(body.Bytes(), payload) {
		t.Fatal("early release or corrupted retry body")
	}
	body.Release()
	if body.Len() != 0 {
		t.Fatal("retained payload")
	}
}
