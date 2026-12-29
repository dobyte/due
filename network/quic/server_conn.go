package quic

import (
	"context"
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
	"github.com/quic-go/quic-go"
)

type serverConn struct {
	id                int64                       // Connection ID
	uid               atomic.Int64                // User ID
	attr              *attr                       // Connection attributes
	state             atomic.Int32                // Connection state
	connMgr           *serverConnMgr              // Connection manager
	rw                sync.RWMutex                // Lock
	wg1               *sync.WaitGroup             // Read wait group
	wg2               *sync.WaitGroup             // Write wait group
	qc                *quic.Conn                  // QUIC connection
	stream            *quic.Stream                // Bidirectional stream
	stop              <-chan struct{}             // Transport cancellation for blocked queue writes
	queue             *queue.Queue[buffer.Buffer] // Message queue
	output            *bufferWriter               // Write helper
	dueBuffers        []buffer.Buffer             // Buffers pending write
	lastHeartbeatTime atomic.Int64                // Time of the last heartbeat
	authMu            sync.Mutex                  // Serializes UID changes and authorization expiry
	authorizeTimer    *time.Timer
	authVersion       uint64
}

var _ network.Conn = &serverConn{}

// ID returns the connection ID.
func (c *serverConn) ID() int64 {
	return c.id
}

// UID returns the user ID, or 0 when none is bound.
func (c *serverConn) UID() int64 {
	return c.uid.Load()
}

// Attr returns the attribute interface.
func (c *serverConn) Attr() network.Attr {
	return c.attr
}

// Bind binds uid to the connection.
//
// A successful bind cancels the authorize check timer.
func (c *serverConn) Bind(uid int64) error {
	return c.setUser(uid, false)
}

// Unbind removes the bound user ID and restarts the authorization timer.
func (c *serverConn) Unbind() error {
	return c.setUser(0, true)
}

func (c *serverConn) setUser(uid int64, check bool) error {
	c.rw.RLock()
	c.authMu.Lock()
	if c.isClosed() {
		c.authMu.Unlock()
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}
	c.uid.Store(uid)
	c.updateAuthorization(check && c.State() == network.ConnOpened)
	c.authMu.Unlock()
	c.rw.RUnlock()
	return nil
}

// Push sends a message.
//
// The message is written to the send queue. Ownership of buf is transferred to the network layer
// only when Push returns nil; otherwise releasing the buffer is left to the caller.
func (c *serverConn) Push(buf buffer.Buffer) error {
	return c.push(nil, buf)
}

// PushIf enqueues only for the captured generation. A failed call leaves buf
// with the caller. The read lock excludes reuse until the write completes.
func (c *serverConn) PushIf(id int64, buf buffer.Buffer) error {
	return c.push(&id, buf)
}

func (c *serverConn) push(expected *int64, buf buffer.Buffer) error {
	if buf == nil || buf.Len() == 0 {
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

	err := c.queue.WriteContext(context.Background(), buf, c.stop)

	c.rw.RUnlock()

	return err
}

// State returns the connection state.
func (c *serverConn) State() network.ConnState {
	return network.ConnState(c.state.Load())
}

// Close closes the connection.
//
// After the connection is closed its object is recycled and reused, so none of its methods or
// attributes may be used afterwards; the identity it carries may drift.
func (c *serverConn) Close(force ...bool) error {
	if len(force) > 0 && force[0] {
		return c.forceClose()
	}
	return c.graceClose(nil)
}

// CloseIf closes the connection forcibly when it is still the connection with the given ID.
//
// The connection object is recycled and reused, so a caller that may hold a stale reference must
// use this method instead of Close to avoid closing a newer connection that reuses the object.
func (c *serverConn) CloseIf(id int64) error {
	return c.forceCloseIf(&id)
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

	qc := c.qc
	c.rw.RUnlock()

	return qc.LocalAddr(), nil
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

	qc := c.qc
	c.rw.RUnlock()

	return qc.RemoteAddr(), nil
}

// init initializes the connection.
//
// It reuses a connection object from the pool, resetting its state, linking it into a partition and
// starting its read and write goroutines under the write lock. The close path takes the same lock
// and is therefore blocked until initialization completes. When the manager has been closed the
// link is refused, initialization is aborted and the state is reset; the caller returns the
// connection object and closes the underlying connection, which prevents ghost connections from
// lingering after the server has stopped.
func (c *serverConn) init(id int64, qc *quic.Conn, stream *quic.Stream) bool {
	c.rw.Lock()

	c.id = id
	c.uid.Store(0)
	c.attr.values.Clear()
	c.state.Store(int32(network.ConnOpened))
	c.qc = qc
	c.stop = qc.Context().Done()
	c.stream = stream
	c.queue = queue.NewQueue[buffer.Buffer](int32(max(minWriteQueueSize, c.connMgr.server.opts.writeQueueSize)), c.connMgr.server.opts.writeTimeout)
	c.output = newBufferWriter(stream)
	c.lastHeartbeatTime.Store(time.Now().UnixNano())

	if !c.connMgr.linkConn(id, c) {
		// The manager has been closed or the reserved entry has already been cleaned up; reset
		// the state, clear the references and abort initialization.
		c.state.Store(int32(network.ConnClosed))
		c.qc = nil
		c.stop = nil
		c.stream = nil
		c.queue = nil
		c.output = nil
		c.rw.Unlock()
		return false
	}

	c.wg1 = &sync.WaitGroup{}
	c.wg2 = &sync.WaitGroup{}

	c.updateAuthorization(true)
	c.wg2.Go(func() { c.write(stream) })
	c.wg1.Go(func() {
		// Shutdown may have started before this goroutine was scheduled.
		if c.State() == network.ConnOpened && c.connMgr.server.connectHandler != nil {
			c.connMgr.server.connectHandler(c)
		}

		c.read(stream)
	})

	c.rw.Unlock()

	return true
}

// reset resets the connection.
//
// It clears the references and state inside the connection object so that it can be safely reused
// after being returned to the pool.
func (c *serverConn) reset() {
	c.wg1 = nil
	c.wg2 = nil
	c.queue = nil
	c.output = nil
	c.attr.values.Clear()
	c.dueBuffers = c.dueBuffers[:0]
}

// checkState checks the connection state.
//
// It returns the error matching the hanged or closed state, and nil when the connection is normal:
// [errors.ErrConnectionHanged] when hanged and [errors.ErrConnectionClosed] when closed.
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

// updateAuthorization runs under the exclusive connection lock during init,
// or under authMu with the connection pinned. Stopping an AfterFunc does not
// revoke a callback that has already started.
func (c *serverConn) updateAuthorization(start bool) {
	timeout := c.connMgr.server.opts.authorizeTimeout
	if timeout <= 0 {
		return
	}
	c.authVersion++
	if c.authorizeTimer != nil {
		c.authorizeTimer.Stop()
		c.authorizeTimer = nil
	}
	if start {
		var (
			id      = c.id
			version = c.authVersion
		)
		c.authorizeTimer = time.AfterFunc(timeout, func() { c.expireAuthorization(id, version) })
	}
}

func (c *serverConn) expireAuthorization(id int64, version uint64) {
	c.rw.RLock()
	c.authMu.Lock()
	claimed := c.id == id && c.authVersion == version && c.UID() == 0 &&
		c.state.CompareAndSwap(int32(network.ConnOpened), int32(network.ConnClosed))
	c.authMu.Unlock()
	c.rw.RUnlock()
	if claimed {
		_ = interrupt(c.qc, true)
		_ = c.doClose(false)
	}
}

// GraceCloseIf drains the write queue only for the captured connection ID.
func (c *serverConn) GraceCloseIf(id int64) error {
	return c.graceClose(&id)
}

// graceClose pins the generation until the marker has been submitted.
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

	var (
		id = c.id
		q  = c.queue
	)
	timer, queued := beginDrain(q, c.qc, c.stop, c.connMgr.server.opts.closeTimeout)
	c.rw.RUnlock()
	if timer != nil {
		defer timer.Stop()
	}
	if queued {
		q.Wait()
	}

	// A force close can recycle the object during the drain.
	c.rw.RLock()
	claimed := c.id == id && c.state.CompareAndSwap(int32(network.ConnHanged), int32(network.ConnClosed))
	c.rw.RUnlock()
	if !claimed {
		return errors.ErrConnectionClosed
	}
	return c.doClose(true)
}

func (c *serverConn) forceClose() error {
	return c.forceCloseIf(nil)
}

func (c *serverConn) forceCloseIf(expected *int64) error {
	c.rw.RLock()
	if expected != nil && c.id != *expected {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}
	var (
		qc      = c.qc
		claimed = c.state.Swap(int32(network.ConnClosed)) != int32(network.ConnClosed)
	)
	c.rw.RUnlock()
	if err := interrupt(qc, claimed); err != nil {
		return err
	}
	return c.doClose(false)
}

// recycleClose forcibly closes the connection if it is still the given one.
//
// The read and write goroutine error paths close the connection asynchronously through the task
// pool. By the time the closure runs, the connection object may already have been recycled, so both
// the connection ID and the stream pointer are compared to avoid closing a new connection by
// mistake.
func (c *serverConn) recycleClose(stream *quic.Stream, id int64) {
	c.rw.RLock()
	match := c.id == id && c.stream == stream
	c.rw.RUnlock()

	if match {
		_ = c.CloseIf(id)
	}
}

// doClose is called once by the owner of the transition to ConnClosed.
// Keep qc reachable until the drain ends so a forced close can interrupt it.
func (c *serverConn) doClose(graceful bool) error {
	c.rw.Lock()
	c.updateAuthorization(false)
	c.queue.Close()
	var (
		qc     = c.qc
		stream = c.stream
	)
	c.stream = nil
	c.rw.Unlock()

	finishTransport(qc, stream, c.wg2, graceful)
	c.wg1.Wait()

	c.rw.Lock()
	c.qc = nil
	c.stop = nil
	c.rw.Unlock()

	for buf := range c.queue.Read() {
		buf.Release()
	}

	if c.connMgr.server.disconnectHandler != nil {
		c.connMgr.server.disconnectHandler(c)
	}

	c.connMgr.recycleConn(c)

	return nil
}

// read reads messages.
//
// It keeps reading messages from the stream, updates the heartbeat time, detects empty and
// heartbeat packets and dispatches them to the receive hook; a read failure triggers a
// recycle-based forced close.
func (c *serverConn) read(stream *quic.Stream) {
	var (
		index = 0
		id    = c.id
	)

	for {
		frameType, heartbeatTime, buf, err := packet.Read(stream)
		if err != nil {
			if !c.isClosed() {
				taskpool.Add(func() { c.recycleClose(stream, id) })
			}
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
			if c.connMgr.server.opts.heartbeatInterval > 0 {
				c.lastHeartbeatTime.Store(time.Now().UnixNano())
			}

			if c.connMgr.server.opts.heartbeatMechanism == RespHeartbeat {
				hb := packet.PackHeartbeat(true)

				c.rw.RLock()
				err := c.queue.WriteContext(context.Background(), hb, c.stop)
				c.rw.RUnlock()

				if err != nil {
					hb.Release()
				}
			}

			if c.connMgr.server.heartbeatHandler != nil {
				c.connMgr.server.heartbeatHandler(c, heartbeatTime)
			}
		} else {
			if c.connMgr.server.opts.heartbeatInterval > 0 {
				index++
				if index%10 == 0 {
					c.lastHeartbeatTime.Store(time.Now().UnixNano())
				}
			}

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
// It takes messages from the write queue in a batch and writes them to the stream, and triggers
// heartbeat detection and dispatch at the heartbeat interval.
func (c *serverConn) write(stream *quic.Stream) {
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

			c.doBatchWrite(stream, buf)
		case t, ok := <-tickerC:
			if !ok {
				return
			}

			if !c.doHandleHeartbeat(stream, t) {
				return
			}
		}
	}
}

// doBatchWrite writes messages in a batch.
//
// It takes tasks from the write queue in a batch and writes them one by one to reduce the number of
// queue channel operations. Writing to a QUIC stream copies in user space, so unlike TCP there is
// no need to aggregate byte slices and dispatch them in one call.
func (c *serverConn) doBatchWrite(stream *quic.Stream, first buffer.Buffer) {
	closeSig := first.Len() == 0

	c.queue.Done(closeSig)

	if closeSig {
		first.Release()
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
	for i, buf := range c.dueBuffers {
		if c.connMgr.server.opts.writeTimeout > 0 {
			_ = stream.SetWriteDeadline(time.Now().Add(c.connMgr.server.opts.writeTimeout))
		}

		if err := c.output.write(buf); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Warnf("write message error: %v", err)

			id := c.id

			taskpool.Add(func() { c.recycleClose(stream, id) })
		}

		buf.Release()
		c.dueBuffers[i] = nil
	}

	c.dueBuffers = c.dueBuffers[:0]
}

// doHandleHeartbeat handles heartbeats.
//
// It checks whether the time of the last received message has timed out and triggers a
// recycle-based forced close when it has; in active periodic heartbeat mode it also dispatches a
// heartbeat packet. It returns whether to keep the write goroutine looping, which is false on a
// heartbeat timeout.
func (c *serverConn) doHandleHeartbeat(stream *quic.Stream, t time.Time) bool {
	if c.lastHeartbeatTime.Load() < t.Add(-2*c.connMgr.server.opts.heartbeatInterval).UnixNano() {
		log.Debugf("connection heartbeat timeout, cid: %d", c.id)

		id := c.id

		taskpool.Add(func() { c.recycleClose(stream, id) })

		return false
	}

	if c.connMgr.server.opts.heartbeatMechanism == TickHeartbeat {
		if c.connMgr.server.opts.writeTimeout > 0 {
			_ = stream.SetWriteDeadline(time.Now().Add(c.connMgr.server.opts.writeTimeout))
		}

		hb := packet.PackHeartbeat(true)

		if err := c.output.write(hb); err != nil {
			log.Warnf("write heartbeat message error: %v", err)
		}

		hb.Release()
	}

	return true
}

// isClosed reports whether the connection state is closed.
func (c *serverConn) isClosed() bool {
	return c.State() == network.ConnClosed
}
