package tcp

import (
	"bufio"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/network"
	"github.com/dobyte/due/v2/packet"
	taskpool "github.com/dobyte/due/v2/task"
	"github.com/dobyte/due/v2/utils/xnet"
)

type serverConn struct {
	id                int64                       // Connection ID
	uid               atomic.Int64                // User ID
	attr              *attr                       // Connection attributes
	state             atomic.Int32                // Connection state
	connMgr           *serverConnMgr              // Connection manager
	rw                sync.RWMutex                // Lock
	wg1               sync.WaitGroup              // Read wait group, reused with the connection object pool
	wg2               sync.WaitGroup              // Write wait group, reused with the connection object pool
	conn              net.Conn                    // Underlying TCP connection
	reader            *bufio.Reader               // Read buffer, reused with the connection object pool
	queue             *queue.Queue[buffer.Buffer] // Message queue
	backlogMu         sync.Mutex
	backlog           atomic.Pointer[writeBacklog]
	dueBuffers        []buffer.Buffer            // Buffers waiting to be written
	netBuffers        net.Buffers                // Byte slices waiting to be written
	lastHeartbeatTime atomic.Int64               // Time of the last received heartbeat
	authorizeTimer    atomic.Pointer[time.Timer] // Authorization timer
}

var _ network.Conn = &serverConn{}

// ID returns the connection ID.
func (c *serverConn) ID() int64 {
	return c.id
}

// UID returns the user ID.
func (c *serverConn) UID() int64 {
	return c.uid.Load()
}

// Attr returns the attribute interface of the connection.
func (c *serverConn) Attr() network.Attr {
	return c.attr
}

// Bind binds the connection to the given user ID.
func (c *serverConn) Bind(uid int64) error {
	c.rw.RLock()

	if c.isClosed() {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}

	c.uid.Store(uid)
	c.uncheckAuthorize()

	c.rw.RUnlock()

	return nil
}

// Unbind unbinds the user ID from the connection.
func (c *serverConn) Unbind() error {
	c.rw.RLock()

	if c.isClosed() {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}

	c.uid.Store(0)
	c.checkAuthorize(c.conn)

	c.rw.RUnlock()

	return nil
}

// Push sends a message.
//
// The caller controls when buf is released when the send fails.
func (c *serverConn) Push(buf buffer.Buffer) error {
	return c.push(nil, buf, false)
}

// PushIf enqueues only for the captured generation. A failed call leaves buf
// with the caller. The read lock excludes reuse until the write completes.
func (c *serverConn) PushIf(id int64, buf buffer.Buffer) error {
	return c.push(&id, buf, false)
}

// PushNoAckIf may defer a short burst on a congested connection. Calls
// requiring acknowledgement or a disconnect always use PushIf instead.
func (c *serverConn) PushNoAckIf(id int64, buf buffer.Buffer) error {
	return c.push(&id, buf, true)
}

// TryPushIf never waits for a queue slot or a connection being recycled.
// On false the caller retains the reference and can fall back to PushIf.
func (c *serverConn) TryPushIf(id int64, buf buffer.Buffer) bool {
	if buf.Len() == 0 || !c.rw.TryRLock() {
		return false
	}
	var sent bool
	if c.id == id && c.State() == network.ConnOpened && c.backlog.Load() == nil {
		sent, _ = c.queue.TryWrite(buf)
	}
	c.rw.RUnlock()
	return sent
}

func (c *serverConn) push(expected *int64, buf buffer.Buffer, noAck bool) error {
	if buf.Len() == 0 {
		return errors.ErrInvalidMessage
	}

	c.rw.RLock()
	if expected != nil && c.id != *expected {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}
	if err := c.checkState(); err != nil {
		c.rw.RUnlock()
		return err
	}

	var err error
	if c.backlog.Load() == nil {
		var sent bool
		if sent, err = c.queue.TryWrite(buf); sent || err != nil {
			c.rw.RUnlock()
			return err
		}
	}
	err = c.pushSlow(buf, noAck)

	c.rw.RUnlock()

	return err
}

// State returns the connection state.
func (c *serverConn) State() network.ConnState {
	return network.ConnState(c.state.Load())
}

// Close closes the connection.
//
// After the connection is closed the connection object is recycled and reused, so none of its
// methods or attributes may be used again (the identity may drift). When force is true the
// connection is closed forcibly.
func (c *serverConn) Close(force ...bool) error {
	if len(force) > 0 && force[0] {
		return c.forceClose()
	} else {
		return c.graceClose(nil)
	}
}

// CloseIf closes the connection forcibly when it is still the connection with the given ID.
//
// The connection object is recycled and reused, so a caller that may hold a stale reference must
// use this method instead of Close to avoid closing a newer connection that reuses the object.
func (c *serverConn) CloseIf(id int64) error {
	c.rw.RLock()

	if c.id != id || c.conn == nil || c.state.Swap(int32(network.ConnClosed)) == int32(network.ConnClosed) {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}

	c.rw.RUnlock()

	c.uncheckAuthorize()

	return c.doClose(true)
}

// LocalIP returns the local IP address.
func (c *serverConn) LocalIP() (string, error) {
	addr, err := c.LocalAddr()
	if err != nil {
		return "", err
	}

	return xnet.ExtractIP(addr)
}

// LocalAddr returns the local address.
func (c *serverConn) LocalAddr() (net.Addr, error) {
	c.rw.RLock()

	if c.isClosed() {
		c.rw.RUnlock()
		return nil, errors.ErrConnectionClosed
	}

	conn := c.conn
	c.rw.RUnlock()

	return conn.LocalAddr(), nil
}

// RemoteIP returns the remote IP address.
func (c *serverConn) RemoteIP() (string, error) {
	addr, err := c.RemoteAddr()
	if err != nil {
		return "", err
	}

	return xnet.ExtractIP(addr)
}

// RemoteAddr returns the remote address.
func (c *serverConn) RemoteAddr() (net.Addr, error) {
	c.rw.RLock()

	if c.isClosed() {
		c.rw.RUnlock()
		return nil, errors.ErrConnectionClosed
	}

	conn := c.conn
	c.rw.RUnlock()

	return conn.RemoteAddr(), nil
}

// init initializes the connection.
//
// It reuses a connection object from the object pool and, under the write lock, resets the state,
// stores the connection in a partition and starts the read and write goroutines. The close path and
// the delayed close tasks of the previous life cycle both need the lock, so they block until
// initialization completes, which prevents the connection object from being recycled before the
// goroutines start. When a partition refuses the store while the server is closing, initialization
// aborts and the caller returns the connection object to the object pool and closes the underlying
// connection. The read goroutine runs the authorization check and the connect hook before reading,
// so no frame is handled before the connect hook returns.
func (c *serverConn) init(conn net.Conn) bool {
	c.rw.Lock()

	c.id = c.connMgr.cid.Add(1)
	c.uid.Store(0)
	c.state.Store(int32(network.ConnOpened))
	c.conn = conn
	c.queue = queue.NewQueue[buffer.Buffer](int32(max(minWriteQueueSize, c.connMgr.server.opts.writeQueueSize)), c.connMgr.server.opts.writeTimeout)
	c.lastHeartbeatTime.Store(time.Now().UnixNano())
	c.authorizeTimer.Store(nil)

	if !c.connMgr.storeConn(conn, c) {
		// The partition has stopped accepting connections, so reset the state and clear the references before aborting initialization.
		c.state.Store(int32(network.ConnClosed))
		c.conn = nil
		c.queue = nil
		c.rw.Unlock()
		return false
	}

	c.wg2.Go(func() { c.write(conn) })
	c.wg1.Go(func() {
		// The connection may have been closed concurrently before initialization completes, so run
		// the authorization check and the connect hook only while it is still opened. Running them
		// before the read loop keeps frames from being handled before the connect hook returns.
		if c.State() == network.ConnOpened {
			c.checkAuthorize(conn)

			if c.connMgr.server.connectHandler != nil {
				c.connMgr.server.connectHandler(c)
			}
		}

		c.read(conn)
	})

	c.rw.Unlock()

	return true
}

// reset resets the connection.
//
// It clears the references and state held by the connection object so that it can be safely reused
// after being returned to the object pool.
func (c *serverConn) reset() {
	c.queue = nil
	c.reader.Reset(nil)
	c.attr.values.Clear()
	c.dueBuffers = c.dueBuffers[:0]
	c.netBuffers = c.netBuffers[:0]
	c.uncheckAuthorize()
}

// checkState checks the connection state. It returns the matching error for the hanged or closed
// state, and nil when the connection is normal.
func (c *serverConn) checkState() error {
	switch c.State() {
	case network.ConnHanged:
		return errors.ErrConnectionHanged
	case network.ConnClosed:
		return errors.ErrConnectionClosed
	default:
		return nil
	}
}

// checkAuthorize performs the authorization check.
//
// It starts the authorization timeout timer and closes the connection when the timeout elapses
// while no user ID has been bound. The timer callback compares both the connection ID and the
// connection pointer so that a recycled connection is not closed by mistake.
func (c *serverConn) checkAuthorize(conn net.Conn) {
	if c.connMgr.server.opts.authorizeTimeout > 0 {
		id := c.id

		if timer := c.authorizeTimer.Swap(time.AfterFunc(c.connMgr.server.opts.authorizeTimeout, func() {
			if c.UID() != 0 {
				return
			}

			c.recycleClose(conn, id)
		})); timer != nil {
			timer.Stop()
		}
	}
}

// uncheckAuthorize cancels the authorization check.
//
// It stops the authorization timeout timer and is used to end the authorization check when a user
// ID is bound or the connection is closed.
func (c *serverConn) uncheckAuthorize() {
	if c.connMgr.server.opts.authorizeTimeout > 0 {
		if timer := c.authorizeTimer.Swap(nil); timer != nil {
			timer.Stop()
		}
	}
}

// GraceCloseIf drains the write queue only for the captured connection ID.
func (c *serverConn) GraceCloseIf(id int64) error {
	return c.graceClose(&id)
}

// graceClose closes the connection gracefully.
//
// It writes a close signal and waits for the write queue to drain before closing the connection, so
// that buffered messages can be delivered as far as possible. When a graceful close timeout is
// configured, the underlying connection is closed once the timeout elapses before the queue drains,
// which forces the wait to end.
func (c *serverConn) graceClose(expected *int64) error {
	c.rw.RLock()
	if expected != nil && c.id != *expected {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}
	if !c.state.CompareAndSwap(int32(network.ConnOpened), int32(network.ConnHanged)) {
		c.rw.RUnlock()
		return errors.ErrConnectionNotOpened
	}
	c.uncheckAuthorize()
	if c.conn == nil {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}
	var (
		err     error
		claimed bool
		pending *writeBacklog
		id      = c.id
		conn    = c.conn
		q       = c.queue
	)
	// The queue may already be full. Keep the timer armed through both
	// marker admission and the final socket write, even after q.Wait returns.
	if timeout := c.connMgr.server.opts.closeTimeout; timeout > 0 {
		timer := time.AfterFunc(timeout, func() { _ = conn.Close() })
		defer timer.Stop()
	}
	// Serialize with a producer that passed checkState before the transition.
	c.backlogMu.Lock()
	pending = c.backlog.Load()
	c.backlogMu.Unlock()
	if pending != nil {
		<-pending.done
	}
	err = q.Write(buffer.NewBytes(nil))
	c.rw.RUnlock()

	if err == nil {
		q.Wait()
	}

	// A force close can finish and recycle the object during the drain.
	c.rw.RLock()
	claimed = c.id == id && c.state.CompareAndSwap(int32(network.ConnHanged), int32(network.ConnClosed))
	c.rw.RUnlock()
	if !claimed {
		return errors.ErrConnectionClosed
	}

	return c.doClose()
}

// forceClose closes the connection forcibly.
//
// It immediately switches the state to closed and closes the connection without waiting for the
// write queue to drain.
func (c *serverConn) forceClose() error {
	if c.state.Swap(int32(network.ConnClosed)) == int32(network.ConnClosed) {
		return errors.ErrConnectionClosed
	}

	c.uncheckAuthorize()

	return c.doClose(true)
}

// recycleClose forcibly closes the connection when it is still the given connection.
//
// The read and write goroutines close the connection asynchronously through the task pool on their
// error paths. By the time the closure runs the connection object may have been recycled and the
// address of the TCP connection may have been reused by the runtime, so both the connection ID and
// the TCP connection pointer must match to avoid closing a new connection by mistake.
func (c *serverConn) recycleClose(conn net.Conn, id int64) {
	c.rw.RLock()
	match := c.id == id && c.conn == conn
	c.rw.RUnlock()

	if match {
		_ = c.CloseIf(id)
	}
}

// doClose performs the close.
//
// It closes the write queue, waits for the read and write goroutines to exit, closes the TCP
// connection, invokes the disconnect handler and returns the connection object to the connection
// pool. When force is true it closes the TCP connection first so that a possibly blocking write in
// the write goroutine is interrupted, preserving the force-close semantics.
func (c *serverConn) doClose(force ...bool) error {
	var (
		err    error
		conn   net.Conn
		forced = len(force) > 0 && force[0]
	)
	// Only the caller that claimed ConnClosed reaches here. A blocked
	// producer holds a read lock, so wake the writer before requesting
	// exclusive access to the queue.
	if forced {
		c.rw.RLock()
		if c.conn != nil {
			err = c.conn.Close()
		}
		c.rw.RUnlock()
	}

	c.rw.Lock()
	if c.conn == nil {
		c.rw.Unlock()
		return errors.ErrConnectionClosed
	}
	// No new admission is possible under the exclusive lock. The backlog
	// worker only needs backlogMu and the writer continues draining.
	if pending := c.backlog.Load(); pending != nil {
		<-pending.done
	}
	c.queue.Close()
	conn = c.conn
	c.conn = nil
	c.rw.Unlock()

	c.wg2.Wait()
	if !forced {
		err = conn.Close()
	}

	c.wg1.Wait()

	for buf := range c.queue.Read() {
		buf.Release()
	}

	if c.connMgr.server.disconnectHandler != nil {
		c.connMgr.server.disconnectHandler(c)
	}

	c.connMgr.recycleConn(conn)

	return err
}

// read reads messages.
//
// It keeps reading messages from the stream, updates the heartbeat time, detects empty and
// heartbeat packets and dispatches them to the receive handler. A read failure triggers a force
// close.
func (c *serverConn) read(conn net.Conn) {
	var (
		index  = 0
		id     = c.id
		reader = c.reader
	)

	reader.Reset(conn)

	for {
		frameType, heartbeatTime, buf, err := packet.Read(reader)
		if err != nil {
			taskpool.Add(func() { c.recycleClose(conn, id) })
			return
		}

		switch c.State() {
		case network.ConnClosed:
			if frameType != packet.FrameHeartbeat {
				buf.Release()
			}
			return
		case network.ConnHanged:
			if frameType != packet.FrameHeartbeat {
				buf.Release()
				return
			}
		}

		if frameType == packet.FrameHeartbeat {
			// update heartbeat time
			if c.connMgr.server.opts.heartbeatInterval > 0 {
				c.lastHeartbeatTime.Store(time.Now().UnixNano())
			}

			// responsive heartbeat
			if c.connMgr.server.opts.heartbeatMechanism == RespHeartbeat {
				hb := packet.PackHeartbeat(true)

				c.rw.RLock()
				err := c.queue.Write(hb)
				c.rw.RUnlock()

				if err != nil {
					hb.Release()
				}
			}

			// trigger heartbeat handler, heartbeat time is not nil
			if c.connMgr.server.heartbeatHandler != nil {
				c.connMgr.server.heartbeatHandler(c, heartbeatTime)
			}
		} else {
			// update heartbeat time
			if c.connMgr.server.opts.heartbeatInterval > 0 {
				index++

				if index%10 == 0 {
					c.lastHeartbeatTime.Store(time.Now().UnixNano())
				}
			}

			// ignore empty packet
			if buf.Len() == 0 {
				buf.Release()
				continue
			}

			if frameType == packet.FrameHandshake && c.connMgr.server.handshakeHandler != nil {
				c.connMgr.server.handshakeHandler(c, buf)
			} else if c.connMgr.server.receiveHandler != nil {
				c.connMgr.server.receiveHandler(c, buf)
			} else {
				buf.Release()
			}
		}
	}
}

// write writes messages.
//
// It takes messages from the write queue in batches and writes them to the connection, and triggers
// heartbeat detection and delivery at the heartbeat interval.
func (c *serverConn) write(conn net.Conn) {
	var tickerC <-chan time.Time

	if c.connMgr.server.opts.heartbeatInterval > 0 {
		ticker := time.NewTicker(c.connMgr.server.opts.heartbeatInterval)
		defer ticker.Stop()
		tickerC = ticker.C
	}

	for {
		select {
		case buf, ok := <-c.queue.Read():
			if !ok {
				return
			}

			c.doBatchWrite(conn, buf)
		case t, ok := <-tickerC:
			if !ok {
				return
			}

			if !c.doHandleHeartbeat(conn, t) {
				// A sender can still hold rw.RLock while waiting for space.
				// Drain without writing until the asynchronous close owns rw.
				for buf := range c.queue.Read() {
					buf.Release()
				}
				return
			}
		}
	}
}

// doBatchWrite drains a batch in queue order and writes its segments together.
func (c *serverConn) doBatchWrite(conn net.Conn, first buffer.Buffer) {
	closeSig := first.Len() == 0

	c.queue.Done(closeSig)

	if closeSig {
		first.Release()
		return
	}

	timeout := c.connMgr.server.opts.writeTimeout
	// Only the writer consumes the queue. A later arrival stays queued
	// for the next write, just as after a non-blocking drain.
	if b, ok := first.(*buffer.Bytes); ok && len(c.queue.Read()) == 0 {
		setWriteDeadline(conn, timeout)
		if _, err := conn.Write(b.Bytes()); err != nil {
			c.handleWriteError(conn, err)
		}
		b.Release()
		return
	}

	c.dueBuffers = c.dueBuffers[:0]
	c.dueBuffers = append(c.dueBuffers, first)

	for len(c.dueBuffers) < maxBatchWriteNum {
		select {
		case buf, ok := <-c.queue.Read():
			if !ok {
				goto OVER
			}

			closeSig = buf.Len() == 0

			c.queue.Done(closeSig)

			if closeSig {
				buf.Release()
				goto OVER
			}

			c.dueBuffers = append(c.dueBuffers, buf)
		default:
			goto OVER
		}
	}

OVER:
	collectBatch(&c.netBuffers, c.dueBuffers)
	if len(c.netBuffers) > 0 {
		setWriteDeadline(conn, timeout)
		if err := writeBatch(&c.netBuffers, conn); err != nil {
			c.handleWriteError(conn, err)
		}
	}

	for i, buf := range c.dueBuffers {
		buf.Release()
		c.dueBuffers[i] = nil
	}
	c.dueBuffers = c.dueBuffers[:0]
}

func (c *serverConn) handleWriteError(conn net.Conn, err error) {
	if errors.Is(err, net.ErrClosed) {
		return
	}
	log.Warnf("write message error: %v", err)
	id := c.id
	taskpool.Add(func() { c.recycleClose(conn, id) })
}

// isClosed reports whether the connection state is closed.
func (c *serverConn) isClosed() bool {
	return c.State() == network.ConnClosed
}

// doHandleHeartbeat handles heartbeats.
//
// It checks whether the time of the last received message has timed out and triggers a force close
// if so; in the active tick heartbeat mode it also sends a heartbeat packet. It returns false when
// the write goroutine should stop because the heartbeat timed out.
func (c *serverConn) doHandleHeartbeat(conn net.Conn, t time.Time) bool {
	if c.lastHeartbeatTime.Load() < t.Add(-2*c.connMgr.server.opts.heartbeatInterval).UnixNano() {
		log.Debugf("connection heartbeat timeout, cid: %d", c.id)

		id := c.id

		taskpool.Add(func() { c.recycleClose(conn, id) })

		return false
	} else {
		if c.connMgr.server.opts.heartbeatMechanism == TickHeartbeat {
			if c.connMgr.server.opts.writeTimeout > 0 {
				_ = conn.SetWriteDeadline(time.Now().Add(c.connMgr.server.opts.writeTimeout))
			}

			hb := packet.PackHeartbeat(true)

			if _, err := conn.Write(hb.Bytes()); err != nil {
				log.Warnf("write heartbeat message error: %v", err)
			}

			hb.Release()
		}

		return true
	}
}
