package quic

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/network"
	"github.com/dobyte/due/v2/packet"
)

func asyncResult(f func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	return done
}

func waitUntil(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

// Hold the writer between batches without relying on scheduling or socket sizes.
type pausedBuffer struct {
	buffer.Buffer
	entered chan struct{}
	resume  chan struct{}
}

func (b *pausedBuffer) Release() {
	b.Buffer.Release()
	close(b.entered)
	<-b.resume
}

func pauseWriter(t *testing.T, c network.Conn) func() {
	t.Helper()
	var (
		b       = &pausedBuffer{Buffer: packet.PackHeartbeat(), entered: make(chan struct{}), resume: make(chan struct{})}
		release = sync.OnceFunc(func() { close(b.resume) })
	)
	t.Cleanup(release)
	if err := c.Push(b); err != nil {
		b.Buffer.Release()
		t.Fatal(err)
	}
	await(t, b.entered)
	return release
}

func TestForceCloseInterruptsFullQueue(t *testing.T) {
	for _, side := range []string{"client", "server"} {
		t.Run(side, func(t *testing.T) {
			s, cert := testServer(t, WithServerWriteQueueSize(minWriteQueueSize), WithServerHeartbeatMechanism(TickHeartbeat))
			connected := make(chan *serverConn, 1)
			s.OnConnect(func(c network.Conn) { connected <- c.(*serverConn) })
			startServer(t, s)
			var (
				client = dialClient(t, s, cert, WithClientWriteQueueSize(minWriteQueueSize))
				server = await(t, connected)
			)
			var (
				c         network.Conn = client
				lock                   = &client.rw
				slots                  = client.dueBuffers[:cap(client.dueBuffers)]
				closeConn              = func() error { return client.Close(true) }
			)
			if side == "server" {
				c, lock, closeConn = server, &server.rw, s.Stop
				slots = server.dueBuffers[:cap(server.dueBuffers)]
			}
			resume := pauseWriter(t, c)
			var accepted [minWriteQueueSize]trackedBuffer
			for i := range accepted {
				accepted[i].data = []byte{1}
				if err := c.Push(&accepted[i]); err != nil {
					t.Fatal(err)
				}
			}
			var (
				rejected = &trackedBuffer{data: []byte{2}}
				pushed   = asyncResult(func() error { return c.Push(rejected) })
			)
			waitUntil(t, func() bool {
				if !lock.TryLock() {
					return true
				}
				lock.Unlock()
				return false
			})
			closed := asyncResult(closeConn)
			if err := await(t, pushed); !errors.Is(err, errors.ErrQueueClosed) || rejected.releases.Load() != 0 {
				t.Fatalf("blocked push: %v, releases: %d", err, rejected.releases.Load())
			}
			rejected.Release()
			resume()
			if err := await(t, closed); err != nil {
				t.Fatal(err)
			}
			for i, b := range slots {
				if b != nil {
					t.Fatalf("batch slot %d retained a released buffer", i)
				}
			}
			for i := range accepted {
				if n := accepted[i].releases.Load(); n != 1 {
					t.Fatalf("buffer %d released %d times", i, n)
				}
			}
		})
	}
}

// The reader never consumes application data. A large write stalls at the
// QUIC flow control limit, even after the end marker has been consumed.
func TestCloseDeadlineCoversStreamWrite(t *testing.T) {
	for _, side := range []string{"client", "server"} {
		t.Run(side, func(t *testing.T) {
			const budget = 100 * time.Millisecond
			s, cert := testServer(t, WithServerCloseTimeout(budget), WithServerHeartbeatMechanism(TickHeartbeat))
			var (
				c          network.Conn
				queued     <-chan buffer.Buffer
				connected  = make(chan *serverConn, 1)
				resumeRead = make(chan struct{})
			)
			s.OnConnect(func(conn network.Conn) {
				connected <- conn.(*serverConn)
				if side == "client" {
					<-resumeRead
				}
			})
			startServer(t, s)
			if side == "client" {
				cc := dialClient(t, s, cert, WithClientCloseTimeout(budget))
				c, queued = cc, cc.queue.Read()
				t.Cleanup(func() { close(resumeRead) })
				await(t, connected)
			} else {
				peer := rawDial(t, s, cert)
				stream, err := peer.OpenStreamSync(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				hb := packet.PackHeartbeat()
				err = writeBuffer(stream, hb)
				hb.Release()
				if err != nil {
					t.Fatal(err)
				}
				sc := await(t, connected)
				c, queued = sc, sc.queue.Read()
			}
			var (
				resume = pauseWriter(t, c)
				big    = &trackedBuffer{data: make([]byte, 4<<20)}
			)
			if err := c.Push(big); err != nil {
				t.Fatal(err)
			}
			closed := asyncResult(func() error { return c.Close() })
			waitUntil(t, func() bool { return len(queued) == 2 })
			resume()
			select {
			case err := <-closed:
				if err != nil || big.releases.Load() != 1 {
					t.Fatalf("close: %v, releases: %d", err, big.releases.Load())
				}
			case <-time.After(5 * budget):
				t.Fatal("stream write outlived the close deadline")
			}
		})
	}
}

func TestCloseDeadlineInterruptsBlockedMarker(t *testing.T) {
	s, cert := testServer(t)
	startServer(t, s)
	var (
		c      = dialClient(t, s, cert, WithClientWriteQueueSize(minWriteQueueSize), WithClientCloseTimeout(100*time.Millisecond))
		stop   = c.stop
		resume = pauseWriter(t, c)
	)
	for range minWriteQueueSize {
		hb := packet.PackHeartbeat()
		if err := c.Push(hb); err != nil {
			hb.Release()
			t.Fatal(err)
		}
	}
	closed := asyncResult(func() error { return c.Close() })
	// No queue slot is available. The transport deadline must fire even
	// though the blocked writer cannot return until we release it.
	select {
	case <-stop:
	case <-time.After(time.Second):
		t.Fatal("close marker blocked past the transport deadline")
	}
	resume()
	if err := await(t, closed); err != nil && !errors.Is(err, errors.ErrConnectionClosed) {
		t.Fatal(err)
	}
}

func TestForceInterruptsClaimedGracefulClose(t *testing.T) {
	s, cert := testServer(t)
	startServer(t, s)
	var (
		c      = dialClient(t, s, cert, WithClientCloseTimeout(10*time.Second))
		stop   = c.stop
		resume = pauseWriter(t, c)
	)
	// Hold the writer in the last batch after it acknowledges the marker.
	var (
		last    = &pausedBuffer{Buffer: packet.PackHeartbeat(), entered: make(chan struct{}), resume: make(chan struct{})}
		release = sync.OnceFunc(func() { close(last.resume) })
	)
	t.Cleanup(release)
	if err := c.Push(last); err != nil {
		last.Buffer.Release()
		t.Fatal(err)
	}
	closed := asyncResult(func() error { return c.Close() })
	waitUntil(t, func() bool { return len(c.queue.Read()) == 2 })
	resume()
	await(t, last.entered)
	waitClosed(t, c)
	if err := c.Close(true); !errors.Is(err, errors.ErrConnectionClosed) {
		t.Fatalf("second close took ownership: %v", err)
	}
	await(t, stop)
	release()
	if err := await(t, closed); err != nil {
		t.Fatal(err)
	}
}

func TestStopWaitsForConcurrentDisconnect(t *testing.T) {
	s, cert := testServer(t)
	var (
		entered   = make(chan struct{})
		resume    = make(chan struct{})
		connected = make(chan network.Conn, 1)
	)
	s.OnConnect(func(c network.Conn) { connected <- c })
	s.OnDisconnect(func(network.Conn) { close(entered); <-resume })
	startServer(t, s)
	dialClient(t, s, cert)
	var (
		c       = await(t, connected)
		release = sync.OnceFunc(func() { close(resume) })
	)
	t.Cleanup(release)
	closed := asyncResult(func() error { return c.Close(true) })
	await(t, entered)
	stopped := asyncResult(s.Stop)
	select {
	case err := <-stopped:
		t.Fatalf("stop returned before disconnect completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	if err := await(t, closed); err != nil {
		t.Fatal(err)
	}
	if err := await(t, stopped); err != nil {
		t.Fatal(err)
	}
}

func TestRestartDuringStopHook(t *testing.T) {
	s, _ := testServer(t)
	var (
		entered = make(chan error, 1)
		resume  = make(chan struct{})
	)
	s.OnStop(func() { entered <- s.Stop(); <-resume })
	startServer(t, s)
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(release)
	stopped := asyncResult(s.Stop)
	if err := await(t, entered); !errors.Is(err, errors.ErrIllegalOperation) {
		t.Fatal(err)
	}
	if err := s.Start(); !errors.Is(err, errors.ErrIllegalOperation) {
		t.Fatalf("start during stop: %v", err)
	}
	release()
	if err := await(t, stopped); err != nil {
		t.Fatal(err)
	}
	startServer(t, s)
}

func TestAuthorizationGeneration(t *testing.T) {
	s, cert := testServer(t, WithServerAuthorizeTimeout(time.Minute))
	connected := make(chan *serverConn, 1)
	s.OnConnect(func(c network.Conn) { connected <- c.(*serverConn) })
	startServer(t, s)
	dialClient(t, s, cert)
	var (
		c       = await(t, connected)
		id      = c.ID()
		version = c.authVersion
	)
	if err := c.Bind(42); err != nil {
		t.Fatal(err)
	}
	c.expireAuthorization(id, version)
	if c.State() != network.ConnOpened {
		t.Fatal("old timer closed a bound connection")
	}
	if err := c.Unbind(); err != nil {
		t.Fatal(err)
	}
	c.expireAuthorization(id, version)
	if c.State() != network.ConnOpened {
		t.Fatal("old timer closed a new authorization window")
	}

	var wg sync.WaitGroup
	for range 1000 {
		wg.Go(func() {
			if err := c.Bind(42); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := c.Unbind(); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		if (c.UID() == 0) != (c.authorizeTimer != nil) {
			t.Fatal("authorization timer and UID disagree")
		}
	}
}
