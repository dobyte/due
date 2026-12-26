package ws

import (
	"testing"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/network"
	"github.com/gorilla/websocket"
)

func TestServerConnGeneration(t *testing.T) {
	var (
		c   = &serverConn{id: 2, queue: queue.NewQueue[buffer.Buffer](1, 0)}
		buf = buffer.NewBytes([]byte("payload"))
	)
	c.state.Store(int32(network.ConnOpened))
	if err := c.PushIf(1, buf); !errors.Is(err, errors.ErrConnectionClosed) || buf.Len() != 7 {
		t.Fatal("stale push must leave ownership with its caller", err)
	}
	if err := c.GraceCloseIf(1); !errors.Is(err, errors.ErrConnectionClosed) || c.State() != network.ConnOpened {
		t.Fatal("stale close changed the new connection", err)
	}
	if len(c.queue.Read()) != 0 {
		t.Fatal("stale operation reached replacement queue")
	}
	if err := c.PushIf(2, buf); err != nil {
		t.Fatal(err)
	}
	if got := <-c.queue.Read(); got != buf {
		t.Fatal("wrong buffer enqueued")
	}
	c.queue.Done(false)
	buf.Release()
	c.queue.Close()
}

// Simulate a forced disconnect followed by reuse before the original drain resumes.
func TestGraceCloseIfRechecksAfterDrain(t *testing.T) {
	var (
		q    = queue.NewQueue[buffer.Buffer](1, 0)
		c    = &serverConn{id: 1, queue: q, conn: &websocket.Conn{}, connMgr: &serverConnMgr{server: &server{opts: &serverOptions{}}}}
		done = make(chan error, 1)
	)
	c.state.Store(int32(network.ConnOpened))
	go func() { done <- c.GraceCloseIf(1) }()
	select {
	case buf := <-q.Read():
		buf.Release()
	case err := <-done:
		t.Fatal("drain returned early", err)
	case <-time.After(2 * time.Second):
		t.Fatal("missing close signal")
	}
	c.rw.Lock()
	c.id = 2
	c.state.Store(int32(network.ConnOpened))
	c.rw.Unlock()
	q.Done(true)
	q.Close()
	select {
	case err := <-done:
		if !errors.Is(err, errors.ErrConnectionClosed) || c.State() != network.ConnOpened {
			t.Fatal("drain closed a new connection", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("drain did not return")
	}
}
