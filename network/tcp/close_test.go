package tcp

import (
	"bytes"
	"io"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/network"
)

type stalledConn struct {
	net.Conn
	started chan struct{}
}

func (c *stalledConn) Write(p []byte) (int, error) {
	select {
	case c.started <- struct{}{}:
	default:
	}
	n, err := c.Conn.Write(p)
	if err != nil {
		return n, net.ErrClosed
	}
	return n, nil
}

func TestCloseWithStalledWriter(t *testing.T) {
	for _, side := range []string{"client", "server"} {
		for _, mode := range []string{"full", "lastBatch", "force"} {
			t.Run(side+"/"+mode, func(t *testing.T) {
				a, b := net.Pipe()
				defer b.Close()
				defer a.Close()
				const timeout = 50 * time.Millisecond
				var (
					c      network.Conn
					rw     *sync.RWMutex
					q      <-chan buffer.Buffer
					pushed = make(chan struct{})
					extra  = &batchBuffer{Buffer: buffer.NewBytes([]byte("blocked"))}
					conn   = &stalledConn{Conn: a, started: make(chan struct{}, 1)}
					done   = make(chan struct{})
				)
				if side == "client" {
					cc := newClientConn(&client{opts: &clientOptions{closeTimeout: timeout, readBufferSize: 4096}}, conn).(*clientConn)
					c, rw, q = cc, &cc.rw, cc.queue.Read()
				} else {
					var (
						mgr = newServerConnMgr(&server{opts: &serverOptions{maxConnNum: 1, closeTimeout: timeout, readBufferSize: 4096}})
						sc  = mgr.connPool.Get().(*serverConn)
					)
					if cap(sc.dueBuffers) != initialBatchSize || cap(sc.netBuffers) != 2*initialBatchSize {
						t.Fatal("unexpected initial storage")
					}
					mgr.total.Add(1)
					if !sc.init(conn) {
						t.Fatal("server init failed")
					}
					c, rw, q = sc, &sc.rw, sc.queue.Read()
				}
				if err := c.Push(buffer.NewBytes([]byte("first"))); err != nil {
					t.Fatal(err)
				}
				select {
				case <-conn.started:
				case <-time.After(2 * time.Second):
					t.Fatal("write never started")
				}
				if mode == "lastBatch" {
					if err := c.Push(buffer.NewBytes([]byte("last"))); err != nil {
						t.Fatal(err)
					}
				} else {
					for range cap(q) {
						if err := c.Push(buffer.NewBytes([]byte("queued"))); err != nil {
							t.Fatal(err)
						}
					}
				}
				if mode == "force" {
					// Make sure the producer already holds the read lock when CloseIf runs.
					go func() {
						if err := c.Push(extra); err != nil {
							extra.Release()
						}
						close(pushed)
					}()
					deadline := time.Now().Add(time.Second)
					for rw.TryLock() {
						rw.Unlock()
						if time.Now().After(deadline) {
							t.Fatal("producer did not block")
						}
						runtime.Gosched()
					}
				}
				go func() {
					if mode == "force" {
						_ = c.(interface{ CloseIf(int64) error }).CloseIf(c.ID())
					} else {
						_ = c.Close()
					}
					close(done)
				}()
				if mode == "lastBatch" {
					// Let the first write through only once the final message and
					// sentinel are queued together. Never read the final batch.
					deadline := time.Now().Add(time.Second)
					for len(q) != 2 {
						if time.Now().After(deadline) {
							t.Fatal("close marker was not queued")
						}
						runtime.Gosched()
					}
					_ = b.SetReadDeadline(deadline)
					if _, err := io.ReadFull(b, make([]byte, len("first"))); err != nil {
						t.Fatal(err)
					}
				}
				select {
				case <-done:
					if mode == "force" {
						<-pushed
						if extra.releases != 1 {
							t.Fatalf("blocked buffer released %d times", extra.releases)
						}
					}
				case <-time.After(2 * time.Second):
					t.Fatal("close stalled")
				}
			})
		}
	}
}

// Fill a real connection queue before allowing the peer to read. This exercises
// growth beyond the initial batch capacity and graceful draining in FIFO order.
func TestBatchGrowthAndDrain(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	var (
		want bytes.Buffer
		conn = &stalledConn{Conn: a, started: make(chan struct{}, 1)}
		c    = newClientConn(&client{opts: &clientOptions{readBufferSize: 4096, closeTimeout: 3 * time.Second}}, conn)
		done = make(chan error, 1)
	)
	for i := range minWriteQueueSize + 1 {
		data := []byte{byte(i), byte(i + 1), byte(i + 2), byte(i + 3)}
		want.Write(data)
		if err := c.Push(buffer.NewNocopyBuffer(data[:1], data[1:2], data[2:3], data[3:])); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			select {
			case <-conn.started:
			case <-time.After(2 * time.Second):
				t.Fatal("first write did not start")
			}
		}
	}
	go func() { done <- c.Close() }()
	_ = b.SetReadDeadline(time.Now().Add(4 * time.Second))
	got, err := io.ReadAll(b)
	if err != nil || !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("drained %d of %d bytes in wrong order or with error %v", len(got), want.Len(), err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}
