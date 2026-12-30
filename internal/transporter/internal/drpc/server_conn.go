package drpc

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/codes"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
	"github.com/dobyte/due/v2/log"
	taskpool "github.com/dobyte/due/v2/task"
)

type ServerConn struct {
	svr               *Server                     // Server
	rw                sync.RWMutex                // Lock
	ctx               context.Context             // Context
	cancel            context.CancelFunc          // Cancel function
	closed            chan struct{}               // Closed after both workers and queue cleanup finish
	wg1               *sync.WaitGroup             // Read wait group
	wg2               *sync.WaitGroup             // Write wait group
	conn              *net.TCPConn                // Underlying connection
	state             atomic.Int32                // Connection state
	queue             *queue.Queue[buffer.Buffer] // Message queue
	dueBuffers        []buffer.Buffer             // Message buffers pending write
	netBuffers        net.Buffers                 // Byte slices pending write
	writeDeadline     time.Time                   // Write deadline (owned by the write goroutine)
	lastHeartbeatTime atomic.Int64                // Time of the last heartbeat
	key               string                      // Connection key
	kind              cluster.Kind                // Instance kind
	inst              string                      // Instance ID
	epoch             uint64                      // Connection epoch
}

func newServerConn(svr *Server, conn *net.TCPConn) *ServerConn {
	c := &ServerConn{}
	c.svr = svr
	c.conn = conn
	c.conn.SetNoDelay(true)
	c.state.Store(connOpened)
	c.lastHeartbeatTime.Store(time.Now().UnixNano())
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.closed = make(chan struct{})
	c.queue = queue.NewQueue[buffer.Buffer](int32(max(128, c.svr.opts.WriteQueueSize)), c.svr.opts.WriteTimeout)
	c.wg1 = &sync.WaitGroup{}
	c.wg2 = &sync.WaitGroup{}
	// Publish before either goroutine can remove the connection. forceClose
	// takes the same lock before waiting for the two workers.
	c.rw.Lock()
	svr.conns.Store(conn, c)
	c.wg2.Go(func() { c.write(conn) })
	c.wg1.Go(func() { c.read(conn) })
	c.rw.Unlock()

	return c
}

// Push pushes a message to the connection.
func (c *ServerConn) Push(buf *buffer.NocopyBuffer) error {
	return c.PushFrame(buf)
}

// PushFrame takes ownership of a complete frame, including on failure.
func (c *ServerConn) PushFrame(buf buffer.Buffer) error {
	c.rw.RLock()

	if err := c.checkState(); err != nil {
		c.rw.RUnlock()

		buf.Release()

		return err
	}

	if err := c.enqueue(buf); err != nil {
		c.rw.RUnlock()

		buf.Release()

		return err
	}

	c.rw.RUnlock()

	return nil
}

// enqueue runs under rw. Cancellation must unblock the sender before
// forceClose can take the exclusive lock and close the queue.
func (c *ServerConn) enqueue(buf buffer.Buffer) error {
	return c.queue.WriteContext(c.ctx, buf, nil)
}

// HandshakeInfo returns the instance kind and instance ID negotiated during the handshake.
func (s *ServerConn) HandshakeInfo() (cluster.Kind, string) {
	return s.kind, s.inst
}

// read reads messages from the stream.
//
// It continuously reads messages, refreshing the liveness time on every data frame (a data frame
// acts as a heartbeat), detecting empty and heartbeat packets, and dispatching the rest to the
// receive hook. A read error triggers a forced close.
func (c *ServerConn) read(conn *net.TCPConn) {
	reader := newReader(conn)

	for {
		isHeartbeat, rt, seq, buf, err := reader.read()
		if err != nil {
			taskpool.Add(func() { c.forceClose() })
			return
		}

		switch state := c.state.Load(); state {
		case connClosed:
			if !isHeartbeat {
				buf.Release()
			}
			return
		case connHanged:
			if isHeartbeat {
				c.lastHeartbeatTime.Store(time.Now().UnixNano())
			} else {
				buf.Release()
				return
			}
		default:
			// ignore heartbeat packet
			if isHeartbeat {
				c.lastHeartbeatTime.Store(time.Now().UnixNano())
			} else {
				// Refresh the liveness time on every data frame, so liveness stays accurate even
				// after the client suppresses idle heartbeats.
				c.lastHeartbeatTime.Store(time.Now().UnixNano())

				// Ignore empty push frames. A request may legitimately carry an empty payload,
				// such as GetState, and must still reach its handler.
				if seq == 0 && buf.Len() == 0 {
					buf.Release()
					continue
				}

				if rt == route.Handshake {
					if state == connAlived {
						buf.Release()
						continue
					}

					if err := c.doHandshake(seq, buf); err != nil {
						log.Warnf("handle handshake error: %v", err)
						taskpool.Add(func() { c.forceClose() })
						return
					}
				} else {
					if state != connAlived {
						buf.Release()
						continue
					}

					c.svr.handleMessage(c, rt, seq, buf)
				}
			}
		}
	}
}

// write writes queued messages to the socket captured during registration.
func (c *ServerConn) write(conn *net.TCPConn) {
	for {
		if c.ctx.Err() != nil {
			return
		}

		select {
		case <-c.ctx.Done():
			return
		case buf, ok := <-c.queue.Read():
			if !ok {
				return
			}

			c.doBatchWrite(conn, buf)
		}
	}
}

// doBatchWrite drains a batch in queue order and writes its segments together.
func (c *ServerConn) doBatchWrite(conn net.Conn, first buffer.Buffer) {
	closeSig := first.Len() == 0

	c.queue.Done(closeSig)

	if closeSig {
		first.Release()
		return
	}

	c.dueBuffers = c.dueBuffers[:0]
	c.dueBuffers = append(c.dueBuffers, first)

	for len(c.dueBuffers) < maxBatchWriteNum {
		// Keep the nonblocking receive on a single channel. Check cancellation
		// before taking another frame, even when the queue stays full.
		if c.ctx.Err() != nil {
			goto OVER
		}
		select {
		case buf, ok := <-c.queue.Read():
			if !ok {
				goto OVER
			}

			closeSig = buf.Len() == 0

			// A graceful close may interrupt socket I/O once acknowledged.
			// Acknowledge the marker only after writing its preceding data.
			if closeSig {
				buf.Release()
				goto OVER
			}

			c.queue.Done(false)
			c.dueBuffers = append(c.dueBuffers, buf)
		default:
			goto OVER
		}
	}

OVER:
	collectBatch(&c.netBuffers, c.dueBuffers)
	if len(c.netBuffers) > 0 {
		if timeout := c.svr.opts.WriteTimeout; timeout > 0 {
			now := time.Now()
			// Extend the deadline only when less than half of it remains, avoiding a netpoller
			// syscall on every batch write.
			if now.Add(timeout / 2).After(c.writeDeadline) {
				c.writeDeadline = now.Add(timeout)
				_ = conn.SetWriteDeadline(c.writeDeadline)
			}
		}

		if err := writeBatch(&c.netBuffers, conn); err != nil {
			if !errors.Is(err, net.ErrClosed) {
				log.Errorf("write message error: %v", err)
				taskpool.Add(func() { c.forceClose() })
			}
		}
	}

	for i, buf := range c.dueBuffers {
		buf.Release()
		c.dueBuffers[i] = nil
	}
	c.dueBuffers = c.dueBuffers[:0]
	if closeSig {
		c.queue.Done(true)
	}
}

// checkHeartbeat force-closes the connection when its heartbeat has timed out at time t.
func (c *ServerConn) checkHeartbeat(t *time.Time) {
	if c.lastHeartbeatTime.Load() < t.Add(-2*heartbeatInterval).UnixNano() {
		taskpool.Add(func() { c.forceClose() })
	}
}

// checkState returns an error matching the connection state.
//
// It reports [errors.ErrConnectionNotAlived] for a connection that has not completed the
// handshake, [errors.ErrConnectionHanged] for a hung connection, [errors.ErrConnectionClosed] for
// a closed connection and nil when the connection is alive.
func (c *ServerConn) checkState() error {
	switch c.state.Load() {
	case connOpened:
		return errors.ErrConnectionNotAlived
	case connHanged:
		return errors.ErrConnectionHanged
	case connClosed:
		return errors.ErrConnectionClosed
	default:
		return nil
	}
}

// graceClose closes the connection gracefully.
//
// It writes a close signal and waits for the write queue to drain before closing the connection,
// so that the buffered messages are delivered as far as possible.
func (c *ServerConn) graceClose() error {
	c.rw.RLock()
	switch {
	case c.state.CompareAndSwap(connOpened, connHanged):
		// ignore
	case c.state.CompareAndSwap(connAlived, connHanged):
		// ignore
	default:
		c.rw.RUnlock()
		return errors.ErrConnectionNotOpened
	}

	if c.conn == nil {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}

	err := c.enqueue(buffer.NewBytes(nil))

	c.rw.RUnlock()

	if err == nil {
		c.queue.Wait()
	}

	return c.forceClose()
}

// forceClose closes the connection immediately.
//
// It switches the state to closed and closes the connection without waiting for the write queue to
// drain. It reports [errors.ErrConnectionClosed] when the connection is already closed.
func (c *ServerConn) forceClose() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.rw.Lock()

	if c.state.Swap(connClosed) == connClosed {
		c.rw.Unlock()
		return errors.ErrConnectionClosed
	}

	if c.conn == nil {
		c.rw.Unlock()
		return errors.ErrConnectionClosed
	}

	var (
		err  error
		conn = c.conn
		key  = c.key
	)
	c.conn = nil
	c.rw.Unlock()

	// Canceling the context cannot wake a socket write. Interrupt I/O first,
	// then let the writer release its current batch before caching the rest.
	err = conn.Close()
	c.wg2.Wait()

	// Close the queue so that a replaying range loop terminates after reading the remaining
	// messages.
	c.queue.Close()

	if key != "" {
		c.svr.doCacheQueue(key, c.queue)
	} else {
		c.queue.Clean(func(buf buffer.Buffer) { buf.Release() })
	}

	c.wg1.Wait()
	c.svr.deleteConn(conn)
	close(c.closed)

	return err
}

// doHandshake handles a handshake request.
func (c *ServerConn) doHandshake(seq uint64, buf buffer.Buffer) error {
	kind, inst, epoch, err := protocol.DecodeHandshakeReq(buf)
	buf.Release()
	if err != nil {
		return err
	}

	buf = protocol.EncodeHandshakeRes(seq, codes.OK)

	c.rw.Lock()
	defer c.rw.Unlock()

	if c.conn == nil {
		buf.Release()
		return errors.ErrConnectionClosed
	}

	if !c.state.CompareAndSwap(connOpened, connAlived) {
		switch c.state.Load() {
		case connHanged:
			buf.Release()
			return errors.ErrConnectionHanged
		case connClosed:
			buf.Release()
			return errors.ErrConnectionClosed
		case connAlived:
			buf.Release()
			return errors.ErrConnectionAlived
		}
	}

	if err := c.enqueue(buf); err != nil {
		buf.Release()
		return err
	}

	c.key = fmt.Sprintf("%s:%s:%d", kind, inst, epoch)
	c.kind, c.inst, c.epoch = kind, inst, epoch

	if queue, ok := c.svr.doLoadQueue(c.key); ok {
		for buf = range queue.Read() {
			if err := c.enqueue(buf); err != nil {
				buf.Release()
				log.Warnf("write cache message failed: %v", err)
			}
		}
	}

	return nil
}
