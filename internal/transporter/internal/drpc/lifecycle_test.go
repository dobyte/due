package drpc

import (
	"context"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
)

func TestEstablishSilentHandshake(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel", "close"} {
		t.Run(mode, func(t *testing.T) {
			ln, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			var (
				opts = &ClientOptions{ID: "client", ConnNum: 1, DialTimeout: 5 * time.Second}
				done = make(chan error, 1)
			)
			if mode == "deadline" {
				opts.DialTimeout = 250 * time.Millisecond
			}
			cli, err := NewClient(ln.Addr().String(), opts)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { done <- cli.Establish(ctx) }()
			_ = ln.SetDeadline(time.Now().Add(3 * time.Second))
			peer, err := ln.AcceptTCP()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
			if _, err = peer.Read(make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "cancel":
				cancel()
			case "close":
				go cli.Close()
			}
			select {
			case err = <-done:
				if mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("deadline: %v", err)
				}
				if mode != "deadline" && !errors.Is(err, context.Canceled) && !errors.Is(err, errors.ErrClientClosed) {
					t.Fatalf("cancel: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("handshake did not stop")
			}
			// Drain any remaining handshake bytes before checking for EOF or reset.
			_, err = io.Copy(io.Discard, peer)
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				t.Fatal(err)
			}
			_ = cli.Close()
		})
	}
}

func TestCallBudgetIncludesEnqueueAndReconnect(t *testing.T) {
	for _, mode := range []string{"full", "reconnect", "dial"} {
		t.Run(mode, func(t *testing.T) {
			var (
				cli  = &Client{opts: &ClientOptions{WriteQueueSize: 128, CallTimeout: 40 * time.Millisecond}}
				c    = newClientConn(cli)
				req  = protocol.EncodeGetStateReq(22)
				done = make(chan error, 1)
			)
			cli.conns = []*ClientConn{c}
			defer cli.Close()
			switch mode {
			case "full":
				c.state.Store(connOpened)
				for range cap(c.queue.Read()) {
					if err := c.queue.Write(buffer.NewBytes([]byte("x"))); err != nil {
						t.Fatal(err)
					}
				}
			case "reconnect":
				c.state.Store(connHanged)
			case "dial":
				c.dialing = true
			}
			go func() {
				_, err := cli.Call(t.Context(), 22, req)
				done <- err
			}()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("call: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("call blocked beyond timeout")
			}
			if req.Len() != 0 || c.pending.delete(22) {
				t.Fatal("request or pending entry retained")
			}
			for len(c.queue.Read()) > 0 {
				buf := <-c.queue.Read()
				if buf == req {
					t.Fatal("timed out request enqueued")
				}
				buf.Release()
			}
		})
	}
}

func TestCloseInterruptsFullClientQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			cli  = &Client{opts: &ClientOptions{}}
			c    = newClientConn(cli)
			done = make(chan error, 1)
			buf  = buffer.NewBytes([]byte("blocked"))
		)
		cli.conns = []*ClientConn{c}
		c.state.Store(connOpened)
		for range cap(c.queue.Read()) {
			if err := c.queue.Write(buffer.NewBytes([]byte("x"))); err != nil {
				t.Fatal(err)
			}
		}
		go func() { done <- cli.Push(context.Background(), buf) }()
		synctest.Wait()
		if err := cli.Close(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; !errors.Is(err, errors.ErrQueueClosed) || buf.Len() != 0 {
			t.Fatalf("blocked push returned %v, retained %d bytes", err, buf.Len())
		}
	})
}

func TestServerStartClose(t *testing.T) {
	for range 10 {
		conn, _ := newTCPPair(t)
		svr := &Server{opts: &ServerOptions{}}
		svr.allocateConn(conn)
		svr.closeAllConns()
		if _, ok := svr.conns.Load(conn); ok {
			t.Fatal("closed connection retained")
		}
	}
}

// blockedWriteConn holds a write until socket shutdown. Loopback can absorb
// even a large payload, so do not depend on a platform's TCP buffer size.
type blockedWriteConn struct {
	net.Conn
	started chan struct{}
}

func (c *blockedWriteConn) Write([]byte) (int, error) {
	close(c.started)
	// The silent peer never sends data. Closing the socket interrupts Read.
	_, err := c.Conn.Read(make([]byte, 1))
	return 0, err
}

func TestServerForceCloseInterruptsWrite(t *testing.T) {
	conn, _ := newTCPPair(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var (
		deadline time.Time
		svr      = &Server{opts: &ServerOptions{}}
		writer   = &blockedWriteConn{Conn: conn, started: make(chan struct{})}
		c        = &ServerConn{
			svr: svr, conn: conn, key: "test:peer:1",
			ctx: ctx, cancel: cancel, closed: make(chan struct{}),
			wg1: &sync.WaitGroup{}, wg2: &sync.WaitGroup{},
			queue: queue.NewQueue[buffer.Buffer](4, 0),
		}
		done   = make(chan error, 1)
		pushed = make(chan error, 1)
		extra  = buffer.NewNocopyBuffer([]byte("blocked"))
		first  = buffer.NewBytes([]byte("first"))
	)
	c.state.Store(connAlived)
	c.wg2.Go(func() { c.doBatchWrite(writer, first) })
	select {
	case <-writer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("write did not start")
	}
	// Fill the backlog and wait until a producer holds the read lock.
	for i := range cap(c.queue.Read()) {
		if err := c.Push(buffer.NewNocopyBuffer([]byte{byte(i)})); err != nil {
			t.Fatal(err)
		}
	}
	go func() { pushed <- c.Push(extra) }()
	deadline = time.Now().Add(time.Second)
	for c.rw.TryLock() {
		c.rw.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("producer did not block")
		}
		runtime.Gosched()
	}
	go func() { done <- c.forceClose() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("socket write blocked close")
	}
	if err := <-pushed; !errors.Is(err, context.Canceled) || extra.Len() != 0 {
		t.Fatalf("blocked producer returned %v, retained %d bytes", err, extra.Len())
	}
	if first.Len() != 0 {
		t.Fatal("interrupted batch was not released")
	}
	q, ok := svr.doLoadQueue(c.key)
	if !ok || len(q.Read()) != cap(c.queue.Read()) {
		t.Fatal("replay queue lost buffered responses")
	}
	for i := range cap(c.queue.Read()) {
		buf := <-q.Read()
		if buf.Len() != 1 || buf.Bytes()[0] != byte(i) {
			t.Fatalf("wrong replay order at %d", i)
		}
		buf.Release()
	}
}

func TestCallWaitsBeforePendingRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			cli  = &Client{opts: &ClientOptions{}}
			c    = newClientConn(cli)
			done = make(chan error, 1)
			req  = protocol.EncodeGetStateReq(23)
		)
		defer c.destroy()
		c.state.Store(connHanged)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			_, err := c.call(ctx, 23, req)
			done <- err
		}()
		synctest.Wait()
		if c.pending.delete(23) {
			t.Fatal("registered a request before reconnect completed")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) || req.Len() != 0 {
			t.Fatalf("canceled call returned %v, retained %d bytes", err, req.Len())
		}
	})
}

func TestServerRestartWhileAccepting(t *testing.T) {
	s, err := NewServer(&ServerOptions{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		if err = s.Start(); err != nil {
			t.Fatal(err)
		}
		peer, err := net.DialTimeout("tcp", s.listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Stop(); err != nil {
			_ = peer.Close()
			t.Fatal(err)
		}
		_ = peer.Close()
		s.conns.Range(func(_, _ any) bool {
			t.Error("connection retained after Stop")
			return false
		})
	}
}

// Both deadlines must cover reconnect, before a pending call even exists.
func TestCallFrameReconnectDeadline(t *testing.T) {
	for _, tc := range []struct {
		parent time.Duration
		call   time.Duration
	}{
		{time.Second, 2 * time.Second},
		{2 * time.Second, time.Second},
		{time.Second, 0},
	} {
		synctest.Test(t, func(t *testing.T) {
			var (
				cli   = &Client{opts: &ClientOptions{CallTimeout: tc.call}}
				c     = newClientConn(cli)
				frame = buffer.NewWriterWithCapacity(1)
				start = time.Now()
			)
			defer c.destroy()
			cli.conns = []*ClientConn{c}
			c.state.Store(connHanged)
			frame.WriteString("a")
			ctx, cancel := context.WithTimeout(t.Context(), tc.parent)
			defer cancel()
			_, err := cli.CallFrame(ctx, 1, frame)
			if err != context.DeadlineExceeded || time.Since(start) != time.Second || frame.Len() != 0 {
				t.Fatalf("parent=%v call=%v: err=%v elapsed=%v remaining=%d", tc.parent, tc.call, err, time.Since(start), frame.Len())
			}
			if tc.parent > time.Second && ctx.Err() != nil {
				t.Fatal("call timeout canceled its parent")
			}
		})
	}
}

// A stopped timer from an earlier call must not end a later wait. Exercise
// reuse directly, since sync.Pool is free to drop entries at any time.
func TestCallWaiterDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			w     = callWaiter{reply: make(chan *buffer.Bytes, 1)}
			start = time.Now()
			reply = buffer.NewBytes([]byte("ok"))
		)
		defer reply.Release()
		w.reply <- reply
		if got, err := w.wait(t.Context(), start.Add(time.Second)); err != nil || got != reply {
			t.Fatal("missing first reply", err)
		}
		go func() {
			time.Sleep(2 * time.Second)
			w.reply <- reply
		}()
		if got, err := w.wait(t.Context(), start.Add(3*time.Second)); err != nil || got != reply {
			t.Fatal("stale timer", err)
		}
		if _, err := w.wait(t.Context(), start.Add(4*time.Second)); err != context.DeadlineExceeded || time.Since(start) != 4*time.Second {
			t.Fatalf("deadline error=%v elapsed=%v", err, time.Since(start))
		}
	})
}

func TestCallBudgetAfterQueueWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			cli   = &Client{opts: &ClientOptions{CallTimeout: time.Second}}
			c     = newClientConn(cli)
			start = time.Now()
			done  = make(chan error, 1)
		)
		defer c.destroy()
		c.state.Store(connOpened)
		for range cap(c.queue.Read()) {
			if err := c.queue.Write(buffer.NewBytes([]byte("busy"))); err != nil {
				t.Fatal(err)
			}
		}
		go func() {
			_, err := c.call(t.Context(), 42, protocol.EncodeStatReqFrame(42, cluster.Conn))
			done <- err
		}()
		synctest.Wait()
		time.Sleep(750 * time.Millisecond)
		(<-c.queue.Read()).Release()
		c.queue.Done(false)
		synctest.Wait()
		if len(c.queue.Read()) != cap(c.queue.Read()) {
			t.Fatal("call did not enter the queue")
		}
		if err := <-done; err != context.DeadlineExceeded || time.Since(start) != time.Second || c.pending.reply(42, nil) {
			t.Fatalf("err=%v elapsed=%v", err, time.Since(start))
		}
	})
}

func TestCallImmediateEnqueueDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cli, c := newIdleClientConn()
		defer c.destroy()
		c.state.Store(connOpened)
		for i, limit := range []time.Duration{time.Second, 2 * time.Second, 0} {
			var (
				start = time.Now()
				seq   = uint64(i + 1)
				want  = min(1500*time.Millisecond, limit)
			)
			if limit == 0 {
				want = 1500 * time.Millisecond
			}
			cli.opts.CallTimeout = limit
			ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
			_, err := c.call(ctx, seq, protocol.EncodeStatReqFrame(seq, cluster.Conn))
			cancel()
			if err != context.DeadlineExceeded || time.Since(start) != want || c.pending.reply(seq, nil) {
				t.Fatalf("limit=%v error=%v elapsed=%v", limit, err, time.Since(start))
			}
			(<-c.queue.Read()).Release()
			c.queue.Done(false)
		}
	})
}

// Either side may win at the deadline. A late response must never reach
// the next call, and exactly one owner must release the response buffer.
func TestCallReplyAtDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, c := newIdleClientConn()
		defer c.destroy()
		c.state.Store(connOpened)
		for i := range 48 {
			var (
				seq   = uint64(i + 1)
				delay = time.Second + time.Duration(i%3-1)*time.Millisecond
				reply = buffer.NewBytes([]byte{byte(i)})
			)
			go func() {
				(<-c.queue.Read()).Release()
				c.queue.Done(false)
				time.Sleep(delay)
				if !c.pending.reply(seq, reply) {
					reply.Release()
				}
			}()
			res, err := c.call(t.Context(), seq, protocol.EncodeStatReqFrame(seq, cluster.User))
			if err == nil {
				if res != reply || delay > time.Second {
					t.Fatal("unexpected reply", seq)
				}
				res.Release()
			} else if err != context.DeadlineExceeded || delay < time.Second {
				t.Fatalf("seq=%d err=%v", seq, err)
			}
			time.Sleep(2 * time.Millisecond)
			synctest.Wait()
			if reply.Len() != 0 || c.pending.delete(seq) {
				t.Fatal("retained reply or call", seq)
			}
		}
	})
}
