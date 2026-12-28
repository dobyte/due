package tcp

import (
	"bytes"
	"io"
	"net"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/network"
)

func TestWriteBacklog(t *testing.T) {
	for _, mode := range []string{"drain", "sync", "force", "grace"} {
		t.Run(mode, func(t *testing.T) {
			a, b := net.Pipe()
			defer a.Close()
			defer b.Close()
			var (
				wg         sync.WaitGroup
				pushErr    error
				closeErr   error
				id         int64
				limit      = maxDeferredWrites
				s          = &server{opts: &serverOptions{maxConnNum: 1, readBufferSize: 4096, closeTimeout: 2 * time.Second}}
				mgr        = newServerConnMgr(s)
				c          = mgr.connPool.Get().(*serverConn)
				conn       = &stalledConn{Conn: a, started: make(chan struct{}, 1)}
				deadline   = time.Now().Add(3 * time.Second)
				want       = make([]byte, 0, 1+minWriteQueueSize+maxDeferredWrites+1)
				refs       = make([]*batchBuffer, 0, cap(want))
				newMessage = func() *batchBuffer {
					var (
						v   = byte(len(want) + 1)
						msg = &batchBuffer{Buffer: buffer.NewBytes([]byte{v})}
					)
					want = append(want, v)
					refs = append(refs, msg)
					return msg
				}
			)
			mgr.total.Add(1)
			if !c.init(conn) {
				t.Fatal("init failed")
			}
			id = c.ID()
			if !c.TryPushIf(id, newMessage()) {
				t.Fatal("first offer failed")
			}
			select {
			case <-conn.started:
			case <-time.After(time.Second):
				t.Fatal("writer did not start")
			}
			for range minWriteQueueSize {
				if !c.TryPushIf(id, newMessage()) {
					t.Fatal("queue filled early")
				}
			}
			if mode == "sync" {
				limit = 1
			}
			for range limit {
				msg := newMessage()
				if c.TryPushIf(id, msg) || c.PushNoAckIf(id, msg) != nil {
					t.Fatal("failed admission on a full queue")
				}
			}
			if got := s.WriteQueueStats(); got.Deferred != int64(limit) || got.Pending != int64(limit) || got.Blocked != 0 {
				t.Fatal(got)
			}
			if mode == "drain" || mode == "sync" {
				last := newMessage()
				wg.Go(func() {
					if mode == "sync" {
						pushErr = c.PushIf(id, last)
					} else {
						pushErr = c.PushNoAckIf(id, last)
					}
				})
				for s.WriteQueueStats().Blocked == 0 {
					if time.Now().After(deadline) {
						t.Fatal("overflow did not apply backpressure")
					}
					runtime.Gosched()
				}
			} else {
				wg.Go(func() { closeErr = c.Close(mode == "force") })
			}
			if mode != "force" {
				got := make([]byte, len(want))
				_ = b.SetReadDeadline(deadline)
				if n, err := io.ReadFull(b, got); err != nil || !bytes.Equal(got, want) {
					t.Fatal("lost or reordered data", n, err)
				}
			}
			wg.Wait()
			if mode == "drain" || mode == "sync" {
				closeErr = c.Close(true)
			}
			if pushErr != nil || closeErr != nil || mgr.total.Load() != 0 {
				t.Fatal(pushErr, closeErr, mgr.total.Load())
			}
			if got := s.WriteQueueStats(); got.Pending != 0 {
				t.Fatal(got)
			}
			for i, msg := range refs {
				if msg.releases != 1 {
					t.Fatal(i, msg.releases)
				}
			}
		})
	}
}

func TestWriteBacklogTimeoutAndGeneration(t *testing.T) {
	const timeout = time.Millisecond
	var (
		s   = &server{opts: &serverOptions{writeTimeout: timeout}}
		c   = &serverConn{id: 2, connMgr: newServerConnMgr(s), queue: queue.NewQueue[buffer.Buffer](1, timeout)}
		buf = buffer.NewBytes([]byte("owned"))
	)
	c.state.Store(int32(network.ConnOpened))
	if c.TryPushIf(1, buf) || c.PushNoAckIf(1, buf) != errors.ErrConnectionClosed {
		t.Fatal("accepted a stale generation")
	}
	if !c.TryPushIf(2, buffer.NewBytes([]byte("first"))) {
		t.Fatal("queue rejected an immediate offer")
	}
	if err := c.PushNoAckIf(2, buf); err != errors.ErrWriteTimeout || buf.Len() != 5 {
		t.Fatal(err, buf.Len())
	}
	if got := s.WriteQueueStats(); got.Timeouts != 1 || got.Deferred != 0 || got.Blocked != 1 || got.Wait < timeout {
		t.Fatal(got)
	}
	buf.Release()
	(<-c.queue.Read()).Release()
	c.queue.Close()
}

func BenchmarkServerWriteQueue(b *testing.B) {
	for _, size := range []int32{256, 1024} {
		b.Run(strconv.Itoa(int(size)), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				q := queue.NewQueue[buffer.Buffer](size, 0)
				q.Close()
			}
		})
	}
}
