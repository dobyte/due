package drpc

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
)

const testAddress = "127.0.0.1:12345"

func builderEndpoints(n int) map[string]*endpoint.Endpoint {
	eps := make(map[string]*endpoint.Endpoint, n)
	for i := range n {
		eps[strconv.Itoa(i)] = endpoint.NewEndpoint("drpc", "127.0.0.1:"+strconv.Itoa(10000+i), false)
	}
	return eps
}

func TestBuilderAddressSetScaleDown(t *testing.T) {
	b := NewBuilder(&ClientOptions{}, func(c *Client) *Client { return c })
	defer b.Close()
	b.UpdateEndpoints(builderEndpoints(256))
	b.UpdateEndpoints(builderEndpoints(128))
	b.UpdateEndpoints(builderEndpoints(64))
	if b.addressPeak != 256 || len(b.addresses) != 64 {
		t.Fatal("gradual shrink lost the high-water mark or retained stale addresses")
	}
	b.UpdateEndpoints(builderEndpoints(32))
	if b.addressPeak != 32 || len(b.addresses) != 32 {
		t.Fatal("oversized address set retained")
	}
	b.UpdateEndpoints(nil)
	if b.addresses == nil || len(b.addresses) != 0 {
		t.Fatal("empty snapshot treated as an uninitialized address set")
	}
}

func BenchmarkBuilderUpdateEndpoints(b *testing.B) {
	for _, n := range []int{32, 512} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var (
				builder = NewBuilder(&ClientOptions{}, func(c *Client) *Client { return c })
				eps     = builderEndpoints(n)
			)
			defer builder.Close()
			builder.UpdateEndpoints(eps)
			for _, ep := range eps {
				if _, err := builder.Build(ep.Address()); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				builder.UpdateEndpoints(eps)
			}
		})
	}
}

func newBuilderClient(t *testing.T) (*Builder[Client], *Client) {
	t.Helper()
	// The virtual clock cannot drive TCP. Publish an empty pool and attach
	// only the connections exercised by each test.
	b := NewBuilder(&ClientOptions{}, func(c *Client) *Client { return c })
	c, err := b.Build(testAddress)
	if err != nil {
		t.Fatal(err)
	}
	return b, c
}

func TestBuilderAddressGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, c := newBuilderClient(t)
		defer b.Close()
		ep := endpoint.NewEndpoint("drpc", testAddress, false)
		b.UpdateEndpoints(map[string]*endpoint.Endpoint{"one": ep, "two": ep})
		b.UpdateEndpoints(map[string]*endpoint.Endpoint{"two": ep})
		time.Sleep(2 * addressGrace)
		b.UpdateEndpoints(nil)
		time.Sleep(addressGrace - time.Millisecond)
		b.UpdateEndpoints(map[string]*endpoint.Endpoint{"restored": ep})
		time.Sleep(2 * addressGrace)
		if got, err := b.Build(testAddress); got != c || err != nil || c.ctx.Err() != nil {
			t.Fatalf("shared or restored address was retired: %v", err)
		}
		b.UpdateEndpoints(nil)
		time.Sleep(addressGrace / 2)
		b.UpdateEndpoints(nil)
		time.Sleep(addressGrace / 2)
		synctest.Wait()
		if c.ctx.Err() == nil {
			t.Fatal("repeated absence extended the grace period")
		}
		// A delayed lookup from a previous snapshot still needs reclamation.
		late, err := b.Build(testAddress)
		if err != nil || late == c {
			t.Fatalf("late build: %v", err)
		}
		time.Sleep(addressGrace)
		synctest.Wait()
		if _, ok := b.clients.Load(testAddress); ok || late.ctx.Err() == nil {
			t.Fatal("late build remained cached without another snapshot")
		}
	})
}

func TestBuilderRetireWaitsForCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, c := newBuilderClient(t)
		defer b.Close()
		var (
			idle = newClientConn(c)
			busy = newClientConn(c)
			done = make(chan error, 1)
		)
		c.conns = []*ClientConn{idle, busy}
		busy.state.Store(connOpened)
		go func() {
			reply, err := c.CallFrame(t.Context(), 7, buffer.NewBytes([]byte("request")), 1)
			if reply != nil {
				reply.Release()
			}
			done <- err
		}()
		(<-busy.queue.Read()).Release()
		b.UpdateEndpoints(nil)
		time.Sleep(addressGrace + retireRetry)
		synctest.Wait()
		if idle.closed.Load() || busy.closed.Load() || !busy.pending.reply(7, buffer.NewBytes([]byte("response"))) {
			t.Fatal("in-flight call did not protect its pool")
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		time.Sleep(retireRetry)
		synctest.Wait()
		if !idle.closed.Load() || !busy.closed.Load() || c.ctx.Err() == nil {
			t.Fatal("idle pool was not retired")
		}
	})
}

func TestBuilderRetirementInterruptsBlockedProducer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, c := newBuilderClient(t)
		defer b.Close()
		var (
			conn = newClientConn(c)
			s    = &session{}
			done = make(chan error, 1)
			late = buffer.NewBytes([]byte("blocked"))
		)
		c.conns = []*ClientConn{conn}
		s.ctx, s.cancel = context.WithCancel(t.Context())
		conn.session.Store(s)
		conn.state.Store(connOpened)
		for range cap(conn.queue.Read()) {
			if err := c.Push(t.Context(), buffer.NewBytes([]byte("accepted"))); err != nil {
				t.Fatal(err)
			}
		}
		go func() { done <- c.Push(t.Context(), late) }()
		synctest.Wait()
		b.UpdateEndpoints(nil)
		time.Sleep(addressGrace)
		synctest.Wait()
		if err := <-done; !errors.Is(err, errors.ErrQueueClosed) || late.Len() != 0 {
			t.Fatalf("blocked producer returned %v with %d bytes", err, late.Len())
		}
		for range cap(conn.queue.Read()) {
			buf := <-conn.queue.Read()
			if buf.Len() == 0 {
				t.Fatal("drain marker overtook an accepted frame")
			}
			buf.Release()
		}
		finishBatch(<-conn.queue.Read(), nil)
		synctest.Wait()
		if c.ctx.Err() == nil {
			t.Fatal("retirement did not finish after writer acknowledgement")
		}
	})
}

func TestBuilderCloseDuringHandshake(t *testing.T) {
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var (
		addr = ln.Addr().String()
		b    = NewBuilder(&ClientOptions{ConnNum: 1, DialTimeout: 10 * time.Second}, func(c *Client) *Client { return c })
		done = make(chan error, 1)
	)
	defer b.Close()
	if err := ln.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	go func() {
		_, err := b.Build(addr)
		done <- err
	}()
	peer, err := ln.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, command, _, req, err := newReader(peer).read()
	if err != nil {
		t.Fatal(err)
	}
	defer req.Release()
	if command != route.Handshake {
		t.Fatalf("expected handshake, got command %d", command)
	}
	// Leave the handshake unanswered. Closing the builder must interrupt it
	// without waiting for the independent dial timeout.
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errors.ErrClientClosed) {
			t.Fatalf("build during shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("close did not interrupt handshake")
	}
	if _, ok := b.clients.Load(addr); ok {
		t.Fatal("published client after shutdown")
	}
}

func TestBuilderCloseBeforePublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			ready  = make(chan *Client)
			resume = make(chan struct{})
			done   = make(chan error, 1)
			b      = NewBuilder(&ClientOptions{}, func(c *Client) *Client {
				ready <- c
				<-resume
				return c
			})
		)
		go func() {
			_, err := b.Build(testAddress)
			done <- err
		}()
		c := <-ready
		if err := b.Close(); err != nil {
			t.Error(err)
		}
		close(resume)
		if err := <-done; !errors.Is(err, errors.ErrClientClosed) || c.ctx.Err() == nil {
			t.Fatalf("late client was not closed: %v", err)
		}
		b.UpdateEndpoints(builderEndpoints(1))
		if _, ok := b.clients.Load(testAddress); ok || b.addresses != nil {
			t.Fatal("late publication or discovery revived a closed builder")
		}
	})
}

func TestBuilderDrainFailureStopsAdmission(t *testing.T) {
	b, c := newBuilderClient(t)
	defer b.Close()
	c.conns = []*ClientConn{newClientConn(c)}
	if err := b.Drain(t.Context()); !errors.Is(err, errors.ErrConnectionClosed) {
		t.Fatalf("missing session: %v", err)
	}
	if err := b.Drain(t.Context()); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("second drain: %v", err)
	}
	if _, err := b.Build(testAddress); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("build after failed drain: %v", err)
	}
}

// Start a retirement with the writer paused before its drain acknowledgement.
// Call only inside a synctest bubble.
func retiringClient(t *testing.T) (*Builder[Client], *Client, *ClientConn) {
	t.Helper()
	b, c := newBuilderClient(t)
	t.Cleanup(func() { _ = b.Close() })
	var (
		conn = newClientConn(c)
		s    = &session{}
	)
	c.conns = []*ClientConn{conn}
	s.ctx, s.cancel = context.WithCancel(t.Context())
	conn.session.Store(s)
	conn.state.Store(connOpened)
	b.UpdateEndpoints(nil)
	time.Sleep(addressGrace)
	synctest.Wait()
	if len(conn.queue.Read()) != 1 || c.ctx.Err() != nil {
		t.Fatal("retirement did not wait for the writer")
	}
	return b, c, conn
}

func TestBuilderRetirementShutdown(t *testing.T) {
	for _, mode := range []string{"drain", "close", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, c, conn := retiringClient(t)
				switch mode {
				case "drain":
					done := make(chan error, 1)
					go func() { done <- b.Drain(t.Context()) }()
					synctest.Wait()
					if len(done) != 0 || len(conn.queue.Read()) != 1 {
						t.Fatal("shutdown skipped or duplicated the active drain")
					}
					finishBatch(<-conn.queue.Read(), nil)
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				case "close":
					start := time.Now()
					if err := b.Close(); err != nil || time.Since(start) != 0 {
						t.Fatalf("close did not interrupt retirement: %v", err)
					}
				case "timeout":
					time.Sleep(retireTimeout)
					synctest.Wait()
				}
				if c.ctx.Err() == nil || len(b.retiring) != 0 {
					t.Fatal("retiring connection was not reclaimed")
				}
			})
		})
	}
}

func TestBuilderRetirementDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, c, conn := retiringClient(t)
		ctx, cancel := context.WithTimeout(t.Context(), retireTimeout/2)
		defer cancel()
		if err := b.Drain(ctx); !errors.Is(err, context.DeadlineExceeded) || c.ctx.Err() != nil {
			t.Fatalf("drain deadline did not leave retirement in progress: %v", err)
		}
		finishBatch(<-conn.queue.Read(), nil)
		synctest.Wait()
		if c.ctx.Err() == nil || len(b.retiring) != 0 {
			t.Fatal("retiring connection was not reclaimed")
		}
	})
}

func TestBuilderRetirementWriteError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, c, conn := retiringClient(t)
		done := make(chan error, 1)
		go func() { done <- b.Drain(t.Context()) }()
		synctest.Wait()
		finishBatch(<-conn.queue.Read(), errors.ErrConnectionClosed)
		if err := <-done; !errors.Is(err, errors.ErrConnectionClosed) {
			t.Fatalf("retiring writer error lost: %v", err)
		}
		if c.ctx.Err() == nil || len(b.retiring) != 0 {
			t.Fatal("retiring connection was not reclaimed")
		}
	})
}

func TestBuilderRetirementRestore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, c, conn := retiringClient(t)
		done := make(chan error, 1)
		b.UpdateEndpoints(map[string]*endpoint.Endpoint{"restored": endpoint.NewEndpoint("drpc", testAddress, false)})
		go func() {
			_, err := b.Build(testAddress)
			done <- err
		}()
		synctest.Wait()
		if len(done) != 0 {
			t.Fatal("restored address overtook its previous writer")
		}
		finishBatch(<-conn.queue.Read(), nil)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		fresh, err := b.Build(testAddress)
		if err != nil || fresh == c || fresh.ctx.Err() != nil {
			t.Fatalf("restored address did not get a live replacement: %v", err)
		}
		if c.ctx.Err() == nil || len(b.retiring) != 0 {
			t.Fatal("retiring connection was not reclaimed")
		}
	})
}

func TestBuilderRetireFlushesQueuedFrames(t *testing.T) {
	server, err := NewServer(&ServerOptions{Addr: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	received := make(chan uint64, 2)
	server.RegisterHandler(route.Trigger, func(_ *ServerConn, seq uint64, buf *buffer.Bytes) error {
		buf.Release()
		received <- seq
		return nil
	})
	if err = server.Start(); err != nil {
		t.Fatal(err)
	}
	defer server.Stop()
	var (
		addr   = server.ListenAddr()
		b      = NewBuilder(&ClientOptions{ID: "gate", Kind: cluster.Gate, ConnNum: 1, DialTimeout: time.Second}, func(c *Client) *Client { return c })
		frame  = &heldFrame{protocol.EncodeTriggerReqFrame(1, cluster.Disconnect, 1, 100), make(chan struct{}), make(chan struct{})}
		resume = sync.OnceFunc(func() { close(frame.resume) })
	)
	defer b.Close()
	defer resume()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := b.Build(addr)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Push(ctx, frame); err != nil {
		t.Fatal(err)
	}
	select {
	case <-frame.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err = c.Push(ctx, protocol.EncodeTriggerReqFrame(2, cluster.Disconnect, 2, 200)); err != nil {
		t.Fatal(err)
	}
	// Expire the real pool without sleeping through the discovery grace.
	v, _ := b.clients.Load(addr)
	b.mu.Lock()
	b.schedule(addr, v.(*cachedClient[Client]), 0)
	b.mu.Unlock()
	select {
	case <-c.conns[0].life.Done():
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err = c.Push(ctx, buffer.NewBytes([]byte("late"))); !errors.Is(err, errors.ErrClientClosed) {
		t.Fatalf("retired client accepted a new frame: %v", err)
	}
	b.UpdateEndpoints(map[string]*endpoint.Endpoint{"restored": endpoint.NewEndpoint("drpc", addr, false)})
	resume()
	fresh, err := b.Build(addr)
	if err != nil || fresh == c || fresh.conns[0].epoch == c.conns[0].epoch || c.ctx.Err() == nil {
		t.Fatalf("restored client did not start a fresh pool: %v", err)
	}
	for i := range 2 {
		select {
		case seq := <-received:
			if seq != uint64(i+1) {
				t.Fatalf("frame %d has sequence %d", i, seq)
			}
		case <-ctx.Done():
			t.Fatal("retirement dropped an accepted frame")
		}
	}
}
