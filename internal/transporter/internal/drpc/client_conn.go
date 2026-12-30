package drpc

import (
	"context"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/codes"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/mode"
)

// session represents the lifetime of one connection; the read and write goroutines use it to
// access the connection and its context.
type session struct {
	ctx           context.Context
	cancel        context.CancelFunc
	conn          *net.TCPConn
	reader        *reader
	writerDone    chan struct{}   // Closed before the writer can initiate a retry.
	dueBuffers    []buffer.Buffer // Message buffers pending write (owned by the write goroutine)
	netBuffers    net.Buffers     // Byte slices pending write (owned by the write goroutine)
	writeDeadline time.Time       // Write deadline (owned by the write goroutine)
}

type ClientConn struct {
	life          context.Context // Spans reconnects, canceled before closing the queue.
	cancel        context.CancelFunc
	cli           *Client                     // Client
	epoch         uint64                      // Connection epoch
	mu            sync.Mutex                  // Guards dialing and state transitions
	cond          *sync.Cond                  // Condition variable for dial completion
	rw            sync.RWMutex                // Serializes queue writes against close, preventing a write to a closed queue from panicking
	calls         sync.RWMutex                // Read-held by RPCs, exclusively acquired only during retirement
	session       atomic.Pointer[session]     // Current session
	state         atomic.Int32                // Connection state
	queue         *queue.Queue[buffer.Buffer] // Message queue
	pending       *pending                    // Pending calls
	dialing       bool                        // Whether a dial is in progress
	closed        atomic.Bool                 // Whether the client has been closed
	lastFaultTime atomic.Int64                // Time of the last fault
}

func newClientConn(cli *Client) *ClientConn {
	c := &ClientConn{}
	c.life, c.cancel = context.WithCancel(context.Background())
	c.cli = cli
	c.epoch = nextEpoch(&connectionEpoch)
	c.state.Store(connClosed)
	c.queue = queue.NewQueue[buffer.Buffer](int32(max(128, cli.opts.WriteQueueSize)), cli.opts.WriteTimeout)
	c.pending = newPending()
	c.cond = sync.NewCond(&c.mu)
	c.lastFaultTime.Store(time.Now().UnixNano())

	return c
}

// wakeOnCancel is installed only while waiting on the condition variable.
// Taking mu prevents a cancellation from being lost just before Wait.
func (c *ClientConn) wakeOnCancel(ctx context.Context) func() bool {
	return context.AfterFunc(ctx, func() {
		c.mu.Lock()
		c.cond.Broadcast()
		c.mu.Unlock()
	})
}

// dial establishes a connection, waiting for an in-flight dial to finish first.
func (c *ClientConn) dial(ctx context.Context) error {
	c.mu.Lock()

	if c.state.Load() == connOpened {
		c.mu.Unlock()
		return nil
	}

	// A dial is already in progress; wait for it to finish before checking the result.
	if c.dialing {
		defer c.wakeOnCancel(ctx)()
		for c.dialing && ctx.Err() == nil && !c.closed.Load() {
			c.cond.Wait()
		}
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	if c.closed.Load() {
		c.mu.Unlock()
		return errors.ErrClientClosed
	}

	if c.state.Load() == connOpened {
		c.mu.Unlock()
		return nil
	}

	c.dialing = true
	c.mu.Unlock()

	// Perform the blocking network dial outside the lock to avoid holding it for a long time.
	dialCtx, cancel := context.WithCancel(ctx)
	var (
		stop = context.AfterFunc(c.life, cancel)
		err  = c.doDial(dialCtx)
	)
	stop()
	cancel()

	c.mu.Lock()
	c.dialing = false
	c.cond.Broadcast()
	c.mu.Unlock()

	return err
}

// doDial performs the dialing loop.
//
// Both dial failures and handshake failures are retried with backoff, so that a handshake failure
// does not give up immediately.
func (c *ClientConn) doDial(ctx context.Context) error {
	var (
		err   error
		retry int
		delay time.Duration
	)

	for {
		if c.closed.Load() {
			return errors.ErrClientClosed
		}

		if err = c.dialAttempt(ctx); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if c.cli.opts.DialRetryTimes >= 0 {
			retry++

			if retry > c.cli.opts.DialRetryTimes {
				c.close()
				return err
			}
		}

		if delay == 0 {
			delay = 5 * time.Millisecond
		} else {
			delay *= 2
		}

		if delay > time.Second {
			delay = time.Second
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// dialAttempt shares the attempt deadline between TCP connect and handshake.
// A successful session outlives the context of the caller that opened it.
func (c *ClientConn) dialAttempt(ctx context.Context) error {
	if timeout := c.cli.opts.DialTimeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var (
		dialer net.Dialer
		stop   func() bool
		s      = &session{}
	)
	conn, err := dialer.DialContext(ctx, c.cli.addr.Network(), c.cli.addr.String())
	if err != nil {
		return err
	}
	s.conn = conn.(*net.TCPConn)
	s.conn.SetNoDelay(true)
	s.reader = newReader(s.conn)

	// DialContext stops observing ctx once connected. Interrupt both handshake
	// operations on cancellation and disarm the callback before publication.
	stop = context.AfterFunc(ctx, func() { _ = conn.Close() })
	err = c.handshake(s)
	if !stop() || ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return err
	}

	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.writerDone = make(chan struct{})
	c.mu.Lock()

	// Discard dial results that arrive while closing, so a destroyed connection is never marked
	// available again and no zombie session is left behind.
	if c.closed.Load() {
		c.mu.Unlock()
		_ = conn.Close()
		s.cancel()
		return errors.ErrClientClosed
	}

	c.session.Store(s)
	c.state.Store(connOpened)
	c.mu.Unlock()

	go c.read(s)
	go c.write(s)

	return nil
}

// handshake performs the handshake synchronously and validates the response.
//
// It does not use any business pending shard.
func (c *ClientConn) handshake(s *session) error {
	const seq = uint64(1)

	req := protocol.EncodeHandshakeReq(seq, c.cli.opts.Kind, c.cli.opts.ID, c.epoch)
	_, err := s.conn.Write(req.Bytes())
	req.Release()
	if err != nil {
		return err
	}

	isHeartbeat, rt, rseq, res, err := s.reader.read()
	if err != nil {
		return err
	}

	if isHeartbeat {
		return errors.ErrInvalidMessage
	}

	defer res.Release()

	if rt != route.Handshake || rseq != seq {
		return errors.ErrInvalidMessage
	}

	code, err := protocol.DecodeHandshakeRes(res)
	if err != nil {
		return err
	}

	if err = codes.CodeToError(code); err != nil {
		return err
	}

	return nil
}

// ready waits for a usable connection before registering a pending call.
// A failed reconnect closes calls belonging to the old session.
func (c *ClientConn) ready(ctx context.Context) error {
	if c.closed.Load() {
		return errors.ErrClientClosed
	}

	switch c.state.Load() {
	case connClosed:
		if mode.IsReleaseMode() || mode.IsPreReleaseMode() {
			if time.Now().UnixNano()-c.lastFaultTime.Load() < c.cli.opts.FaultRecoveryTime.Nanoseconds() {
				return errors.ErrConnectionClosed
			}
		}

		return c.dial(ctx)
	case connHanged:
		return c.wait(ctx)
	}

	return nil
}

func (c *ClientConn) enqueue(ctx context.Context, buf buffer.Buffer) error {
	c.rw.RLock()
	err := c.queue.WriteContext(ctx, buf, c.life.Done())
	c.rw.RUnlock()

	return err
}

// push sends a message, releasing buf on failure.
func (c *ClientConn) push(ctx context.Context, buf buffer.Buffer) error {
	err := c.ready(ctx)
	if err == nil {
		err = c.enqueue(ctx, buf)
	}
	if err != nil {
		buf.Release()
	}
	return err
}

// call uses one absolute deadline for reconnect, enqueue and response. A
// connection that can send immediately only needs a timer for the last step.
func (c *ClientConn) call(ctx context.Context, seq uint64, buf buffer.Buffer) (buffer.Buffer, error) {
	var deadline time.Time
	if timeout := c.cli.opts.CallTimeout; timeout > 0 {
		limit := time.Now().Add(timeout)
		if parent, ok := ctx.Deadline(); !ok || limit.Before(parent) {
			deadline = limit
		}
	}

	if c.closed.Load() || c.state.Load() != connOpened {
		if !deadline.IsZero() {
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, deadline)
			defer cancel()
			deadline = time.Time{}
		}
		if err := c.ready(ctx); err != nil {
			buf.Release()
			return nil, err
		}
	}

	waiter, _ := c.cli.waiters.Get().(*callWaiter)
	if waiter == nil {
		waiter = &callWaiter{reply: make(chan *buffer.Bytes, 1)}
	}
	c.pending.store(seq, waiter.reply)
	res, err := c.sendCall(ctx, deadline, buf, waiter)
	if err != nil {
		c.discard(seq, waiter.reply)
		return nil, err
	}
	// Only reply removes the entry and sends a single value. The channel
	// is now empty and closeAll can no longer reach it.
	c.cli.waiters.Put(waiter)
	return res, nil
}

// A nonzero deadline is the internal time limit not already enforced by ctx.
func (c *ClientConn) sendCall(ctx context.Context, deadline time.Time, buf buffer.Buffer, waiter *callWaiter) (*buffer.Bytes, error) {
	if !deadline.IsZero() {
		sent, err := c.tryEnqueue(ctx, buf, deadline)
		if err != nil {
			buf.Release()
			return nil, err
		}
		if sent {
			return waiter.wait(ctx, deadline)
		}
		// The queue or lock was busy. Preserve the original deadline through
		// both the blocking write and the subsequent response wait.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	if err := c.enqueue(ctx, buf); err != nil {
		buf.Release()
		return nil, err
	}
	return waiter.wait(ctx, time.Time{})
}

// tryEnqueue mirrors WriteContext's cancellation checks under the same close
// guard. On contention the caller falls back to the original timed enqueue.
func (c *ClientConn) tryEnqueue(ctx context.Context, buf buffer.Buffer, deadline time.Time) (bool, error) {
	if !c.rw.TryRLock() {
		return false, nil
	}
	var (
		sent bool
		err  = ctx.Err()
	)
	if err == nil {
		switch {
		case c.life.Err() != nil:
			err = errors.ErrQueueClosed
		case time.Until(deadline) <= 0:
			err = context.DeadlineExceeded
		default:
			sent, err = c.queue.TryWrite(buf)
		}
	}
	c.rw.RUnlock()
	return sent, err
}

type callWaiter struct {
	reply   chan *buffer.Bytes
	timer   *time.Timer
	expired <-chan struct{}
}

func (w *callWaiter) wait(ctx context.Context, deadline time.Time) (*buffer.Bytes, error) {
	if deadline.IsZero() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res, ok := <-w.reply:
			if !ok {
				return nil, errors.ErrConnectionHanged
			}
			return res, nil
		}
	}

	// Only a stopped timer may be reset. The callback captures its own
	// channel so even a concurrent expiration cannot touch a later call.
	if w.timer == nil {
		expired := make(chan struct{})
		w.expired = expired
		w.timer = time.AfterFunc(time.Until(deadline), func() { close(expired) })
	} else {
		w.timer.Reset(time.Until(deadline))
	}
	select {
	case <-ctx.Done():
		w.timer.Stop()
		return nil, ctx.Err()
	case <-w.expired:
		return nil, context.DeadlineExceeded
	case res, ok := <-w.reply:
		if !w.timer.Stop() {
			w.timer = nil
			w.expired = nil
		}
		if !ok {
			return nil, errors.ErrConnectionHanged
		}
		return res, nil
	}
}

// read reads and dispatches incoming messages until the session ends.
func (c *ClientConn) read(s *session) {
	for {
		if s.ctx.Err() != nil {
			return
		}

		isHeartbeat, _, seq, buf, err := s.reader.read()
		if err != nil {
			c.retry(s)
			return
		}

		if isHeartbeat {
			continue
		}

		if !c.pending.reply(seq, buf) {
			buf.Release()
		}
	}
}

// write relinquishes the shared queue before retrying. A read failure can be
// retrying concurrently and must be able to join this writer in either case.
func (c *ClientConn) write(s *session) {
	retry := c.writeLoop(s)
	close(s.writerDone)
	if retry {
		c.retry(s)
	}
}

// writeLoop writes queued messages to the connection and reports whether to retry.
//
// Messages are taken from the queue in batches. An idle connection sends a heartbeat at a fixed
// interval; because a data frame itself proves liveness, no heartbeat is sent while busy. The
// first heartbeat timer includes random jitter to spread out the heartbeat spikes produced when a
// cluster starts all at once.
func (c *ClientConn) writeLoop(s *session) bool {
	var lastWrite time.Time

	timer := time.NewTimer(time.Duration(rand.Int64N(int64(heartbeatInterval))))
	defer timer.Stop()

	for {
		select {
		case <-s.ctx.Done():
			return false
		case <-timer.C:
			// Send a heartbeat only when the connection is idle: a data frame itself proves liveness.
			if time.Since(lastWrite) >= heartbeatInterval {
				if c.cli.opts.WriteTimeout > 0 {
					s.writeDeadline = time.Now().Add(c.cli.opts.WriteTimeout)
					_ = s.conn.SetWriteDeadline(s.writeDeadline)
				}

				if _, err := s.conn.Write(protocol.Heartbeat()); err != nil {
					log.Warnf("write heartbeat message error: %v", err)
					return true
				}

				lastWrite = time.Now()
			}

			timer.Reset(heartbeatInterval)
		case buf, ok := <-c.queue.Read():
			if !ok {
				return false
			}

			if err := c.doBatchWrite(s, buf); err != nil {
				return true
			}

			lastWrite = time.Now()
		}
	}
}

// drainSignal is a local end-of-queue marker. Its empty payload is never sent.
// The writer may finish after the shutdown deadline, so it must not block.
type drainSignal struct {
	buffer.Writer
	done chan error
}

// drain waits for the active writer to finish the last batch, including frames
// already removed from the queue. Never dial a new session during shutdown.
func (c *ClientConn) drain(ctx context.Context) error {
	if c.closed.Load() {
		// A retiring connection has canceled life. Join any producer that
		// passed its cancellation check before appending the marker.
		c.rw.Lock()
		c.rw.Unlock()
	}
	s := c.session.Load()
	if s == nil || c.state.Load() != connOpened {
		return errors.ErrConnectionClosed
	}
	end := &drainSignal{done: make(chan error, 1)}
	c.rw.RLock()
	err := c.queue.WriteUntil(ctx, end, s.ctx.Done())
	c.rw.RUnlock()
	if err != nil {
		return err
	}
	select {
	case err := <-end.done:
		if c.session.Load() != s || s.ctx.Err() != nil {
			return errors.ErrConnectionClosed
		}
		return err
	case <-s.ctx.Done():
		return errors.ErrConnectionClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func finishBatch(end buffer.Buffer, err error) {
	if signal, ok := end.(*drainSignal); ok {
		signal.done <- err
	}
	end.Release()
}

// doBatchWrite drains a batch in queue order and writes its segments together.
func (c *ClientConn) doBatchWrite(s *session, first buffer.Buffer) (err error) {
	var (
		end      buffer.Buffer
		closeSig = first.Len() == 0
	)

	c.queue.Done(closeSig)

	if closeSig {
		finishBatch(first, nil)
		return
	}

	s.dueBuffers = s.dueBuffers[:0]
	s.dueBuffers = append(s.dueBuffers, first)

	for len(s.dueBuffers) < maxBatchWriteNum {
		select {
		case buf, ok := <-c.queue.Read():
			if !ok {
				goto OVER
			}

			closeSig = buf.Len() == 0

			c.queue.Done(closeSig)

			if closeSig {
				end = buf
				goto OVER
			}

			s.dueBuffers = append(s.dueBuffers, buf)
		default:
			goto OVER
		}
	}

OVER:
	collectBatch(&s.netBuffers, s.dueBuffers)
	if len(s.netBuffers) > 0 {
		if timeout := c.cli.opts.WriteTimeout; timeout > 0 {
			now := time.Now()
			// Extend the deadline only when less than half of it remains, avoiding a netpoller
			// syscall on every batch write.
			if now.Add(timeout / 2).After(s.writeDeadline) {
				s.writeDeadline = now.Add(timeout)
				_ = s.conn.SetWriteDeadline(s.writeDeadline)
			}
		}

		err = writeBatch(&s.netBuffers, s.conn)
	}

	for i, buf := range s.dueBuffers {
		buf.Release()
		s.dueBuffers[i] = nil
	}
	s.dueBuffers = s.dueBuffers[:0]

	if end != nil {
		finishBatch(end, err)
	}

	if err != nil && !errors.Is(err, net.ErrClosed) {
		log.Errorf("write message error: %v", err)
	}

	return
}

// retry retries the dial after a connection error.
//
// It reconnects only when s is still the current session, so that an old read or write goroutine
// cannot disrupt a new connection.
func (c *ClientConn) retry(s *session) {
	if c.closed.Load() {
		return
	}

	c.mu.Lock()
	if c.session.Load() != s || c.state.Load() != connOpened {
		c.mu.Unlock()
		return
	}
	c.state.Store(connHanged)
	c.mu.Unlock()

	_ = s.conn.Close()
	s.cancel()

	// Cancellation alone does not exclude a ready queue receive. Publish the
	// next session only after the old writer can no longer take frames or a
	// drain marker from the queue shared across reconnects.
	select {
	case <-s.writerDone:
	case <-c.life.Done():
		return
	}

	if err := c.dial(c.life); err != nil {
		log.Warnf("retry dial failed: %v", err)
	}
}

// close closes the connection.
//
// It is called when dial retries are exhausted and moves the connection to the closed state. The
// queue stays open so that a later reconnect can resend messages, but all pending calls are woken
// up so that they do not block until their call timeout.
func (c *ClientConn) close() {
	c.mu.Lock()
	if c.state.Load() == connClosed {
		c.mu.Unlock()
		return
	}
	c.state.Store(connClosed)
	s := c.session.Load()
	c.session.Store(nil)
	c.cond.Broadcast()
	c.mu.Unlock()

	c.lastFaultTime.Store(time.Now().UnixNano())

	if s != nil {
		if s.conn != nil {
			_ = s.conn.Close()
		}
		s.cancel()
	}

	c.pending.closeAll()
}

// destroy destroys the connection.
//
// It closes the session and the message queue, releases the backlog of messages and fully
// reclaims the connection's resources.
func (c *ClientConn) destroy() {
	c.closed.Store(true)
	c.cancel()
	c.mu.Lock()
	s := c.session.Load()
	c.session.Store(nil)
	c.state.Store(connClosed)
	c.cond.Broadcast()
	c.mu.Unlock()

	c.lastFaultTime.Store(time.Now().UnixNano())

	if s != nil {
		if s.conn != nil {
			_ = s.conn.Close()
		}
		s.cancel()
	}

	// Wait for producers interrupted by cancel before closing the queue.
	c.rw.Lock()
	c.queue.Close()
	c.rw.Unlock()

	for buf := range c.queue.Read() {
		if buf != nil {
			buf.Release()
		}
	}

	c.pending.closeAll()
}

// wait waits until the connection is reconnected or closed.
func (c *ClientConn) wait(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	defer c.wakeOnCancel(ctx)()
	for c.state.Load() == connHanged && ctx.Err() == nil {
		c.cond.Wait()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if c.state.Load() == connOpened {
		return nil
	}

	return errors.ErrConnectionClosed
}

func (c *ClientConn) discard(seq uint64, call chan *buffer.Bytes) {
	c.pending.delete(seq)

	select {
	case buf, ok := <-call:
		if ok && buf != nil {
			buf.Release()
		}
	default:
	}
}
