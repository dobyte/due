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

type clientConn struct {
	rw                sync.RWMutex                // Lock
	id                int64                       // Connection ID
	uid               atomic.Int64                // User ID
	attr              *attr                       // Connection attributes
	qc                *quic.Conn                  // QUIC connection
	stream            *quic.Stream                // Bidirectional stream
	state             atomic.Int32                // Connection state
	cli               *client                     // Client
	wg1               *sync.WaitGroup             // Read wait group
	wg2               *sync.WaitGroup             // Write wait group
	stop              <-chan struct{}             // Transport cancellation for blocked queue writes
	queue             *queue.Queue[buffer.Buffer] // Message queue
	output            *bufferWriter               // Write helper
	dueBuffers        []buffer.Buffer             // Buffers pending write
	lastHeartbeatTime atomic.Int64                // Time of the last heartbeat
}

var _ network.Conn = &clientConn{}

// newClientConn returns a new client connection.
func newClientConn(cli *client, qc *quic.Conn, stream *quic.Stream) network.Conn {
	c := &clientConn{}
	c.id = cli.cid.Add(1)
	c.attr = &attr{}
	c.qc = qc
	c.stop = qc.Context().Done()
	c.stream = stream
	c.cli = cli
	c.state.Store(int32(network.ConnOpened))
	c.queue = queue.NewQueue[buffer.Buffer](int32(max(minWriteQueueSize, cli.opts.writeQueueSize)), cli.opts.writeTimeout)
	c.output = newBufferWriter(stream)
	c.dueBuffers = make([]buffer.Buffer, 0, maxBatchWriteNum)
	c.lastHeartbeatTime.Store(time.Now().UnixNano())
	c.wg1 = &sync.WaitGroup{}
	c.wg2 = &sync.WaitGroup{}

	c.wg2.Go(func() { c.write(stream) })
	c.wg1.Go(func() {
		// The connect hook runs before the read loop so that it always fires before the
		// receive hook.
		if cli.connectHandler != nil {
			cli.connectHandler(c)
		}
		c.read(stream)
	})

	return c
}

// ID returns the connection ID.
func (c *clientConn) ID() int64 {
	return c.id
}

// UID returns the user ID, or 0 when none is bound.
func (c *clientConn) UID() int64 {
	return c.uid.Load()
}

// Attr returns the attribute interface.
func (c *clientConn) Attr() network.Attr {
	return c.attr
}

// Bind binds uid to the connection.
func (c *clientConn) Bind(uid int64) error {
	c.rw.RLock()

	if c.isClosed() {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}

	c.uid.Store(uid)

	c.rw.RUnlock()

	return nil
}

// Unbind removes the bound user ID.
func (c *clientConn) Unbind() error {
	c.rw.RLock()

	if c.isClosed() {
		c.rw.RUnlock()
		return errors.ErrConnectionClosed
	}

	c.uid.Store(0)

	c.rw.RUnlock()

	return nil
}

// Push sends a message.
//
// The message is written to the send queue. Ownership of buf is transferred to the network layer
// only when Push returns nil; otherwise releasing the buffer is left to the caller.
func (c *clientConn) Push(buf buffer.Buffer) error {
	if buf == nil || buf.Len() == 0 {
		return errors.ErrInvalidMessage
	}

	c.rw.RLock()

	if err := c.checkState(); err != nil {
		c.rw.RUnlock()
		return err
	}

	err := c.queue.WriteContext(context.Background(), buf, c.stop)

	c.rw.RUnlock()

	return err
}

// State returns the connection state.
func (c *clientConn) State() network.ConnState {
	return network.ConnState(c.state.Load())
}

// Close closes the connection.
func (c *clientConn) Close(force ...bool) error {
	if len(force) > 0 && force[0] {
		return c.forceClose()
	}
	return c.graceClose()
}

// CloseIf closes the connection forcibly when it is still the connection with the given ID.
func (c *clientConn) CloseIf(id int64) error {
	if c.id != id {
		return errors.ErrConnectionClosed
	}

	return c.forceClose()
}

// LocalIP returns the local IP address.
func (c *clientConn) LocalIP() (string, error) {
	addr, err := c.LocalAddr()
	if err != nil {
		return "", err
	}

	return xnet.ExtractIP(addr)
}

// LocalAddr returns the local address.
func (c *clientConn) LocalAddr() (net.Addr, error) {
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
func (c *clientConn) RemoteIP() (string, error) {
	addr, err := c.RemoteAddr()
	if err != nil {
		return "", err
	}

	return xnet.ExtractIP(addr)
}

// RemoteAddr returns the remote address.
func (c *clientConn) RemoteAddr() (net.Addr, error) {
	c.rw.RLock()

	if c.isClosed() {
		c.rw.RUnlock()
		return nil, errors.ErrConnectionClosed
	}

	qc := c.qc
	c.rw.RUnlock()

	return qc.RemoteAddr(), nil
}

// checkState checks the connection state.
//
// It returns the error matching the hanged or closed state, and nil when the connection is normal:
// [errors.ErrConnectionHanged] when hanged and [errors.ErrConnectionClosed] when closed.
func (c *clientConn) checkState() error {
	switch c.State() {
	case network.ConnHanged:
		return errors.ErrConnectionHanged
	case network.ConnClosed:
		return errors.ErrConnectionClosed
	default:
		return nil
	}
}

// graceClose serializes the end marker with queue shutdown.
func (c *clientConn) graceClose() error {
	c.rw.RLock()
	if !c.state.CompareAndSwap(int32(network.ConnOpened), int32(network.ConnHanged)) {
		c.rw.RUnlock()
		return errors.ErrConnectionNotOpened
	}

	q := c.queue
	timer, queued := beginDrain(q, c.qc, c.stop, c.cli.opts.closeTimeout)
	c.rw.RUnlock()
	if timer != nil {
		defer timer.Stop()
	}
	if queued {
		q.Wait()
	}

	claimed := c.state.CompareAndSwap(int32(network.ConnHanged), int32(network.ConnClosed))
	if !claimed {
		return errors.ErrConnectionClosed
	}
	return c.doClose(true)
}

func (c *clientConn) forceClose() error {
	c.rw.RLock()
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

// doClose is called once by the owner of the transition to ConnClosed.
// Keep qc reachable until the drain ends so a forced close can interrupt it.
func (c *clientConn) doClose(graceful bool) error {
	c.rw.Lock()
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
	c.output = nil
	c.stop = nil
	c.rw.Unlock()

	for buf := range c.queue.Read() {
		buf.Release()
	}

	if c.cli.disconnectHandler != nil {
		c.cli.disconnectHandler(c)
	}

	return nil
}

// read reads messages.
//
// It keeps reading messages from the stream, updates the heartbeat time, detects empty and
// heartbeat packets and dispatches them to the receive hook; a read failure triggers a forced close.
func (c *clientConn) read(stream *quic.Stream) {
	var index = 0

	for {
		frameType, heartbeatTime, buf, err := packet.Read(stream)
		if err != nil {
			if !c.isClosed() {
				taskpool.Add(func() { c.forceClose() })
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
			if c.cli.opts.heartbeatInterval > 0 {
				c.lastHeartbeatTime.Store(time.Now().UnixNano())
			}

			if c.cli.heartbeatHandler != nil {
				c.cli.heartbeatHandler(c, heartbeatTime)
			}
		} else {
			if c.cli.opts.heartbeatInterval > 0 {
				index++
				if index%10 == 0 {
					c.lastHeartbeatTime.Store(time.Now().UnixNano())
				}
			}

			if buf.Len() == 0 {
				buf.Release()
				continue
			}

			if frameType == packet.FrameHandshake && c.cli.handshakeHandler != nil {
				c.cli.handshakeHandler(c, buf)
			} else if c.cli.receiveHandler != nil {
				c.cli.receiveHandler(c, buf)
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
func (c *clientConn) write(stream *quic.Stream) {
	var tickerC <-chan time.Time

	if c.cli.opts.heartbeatInterval > 0 {
		ticker := time.NewTicker(c.cli.opts.heartbeatInterval)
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
func (c *clientConn) doBatchWrite(stream *quic.Stream, first buffer.Buffer) {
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
		if c.cli.opts.writeTimeout > 0 {
			_ = stream.SetWriteDeadline(time.Now().Add(c.cli.opts.writeTimeout))
		}

		if err := c.output.write(buf); err != nil && !errors.Is(err, net.ErrClosed) {
			log.Warnf("write message error: %v", err)
			taskpool.Add(func() { c.forceClose() })
		}

		buf.Release()
		c.dueBuffers[i] = nil
	}

	c.dueBuffers = c.dueBuffers[:0]
}

// doHandleHeartbeat handles heartbeats.
//
// It checks whether the time of the last received message has timed out and triggers a forced close
// when it has; otherwise it dispatches a heartbeat packet. It returns whether to keep the write
// goroutine looping, which is false on a heartbeat timeout.
func (c *clientConn) doHandleHeartbeat(stream *quic.Stream, t time.Time) bool {
	if c.lastHeartbeatTime.Load() < t.Add(-2*c.cli.opts.heartbeatInterval).UnixNano() {
		log.Debugf("connection heartbeat timeout, cid: %d", c.id)

		taskpool.Add(func() { c.forceClose() })

		return false
	}

	if c.cli.opts.writeTimeout > 0 {
		_ = stream.SetWriteDeadline(time.Now().Add(c.cli.opts.writeTimeout))
	}

	hb := packet.PackHeartbeat()

	if err := c.output.write(hb); err != nil {
		log.Warnf("write heartbeat message error: %v", err)
	}

	hb.Release()

	return true
}

// isClosed reports whether the connection state is closed.
func (c *clientConn) isClosed() bool {
	return c.State() == network.ConnClosed
}
