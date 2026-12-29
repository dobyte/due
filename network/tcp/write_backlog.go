package tcp

import (
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
)

// At most one quarter of a socket write batch. Only a full queue allocates
// this storage. Do not refill a draining burst indefinitely: synchronous
// senders and the close marker waiting behind it must make progress.
const maxDeferredWrites = maxBatchWriteNum / 4

type writeBacklog struct {
	done  chan struct{}
	items [maxDeferredWrites]buffer.Buffer
	count int
}

type writeCounters struct {
	deferred atomic.Int64
	pending  atomic.Int64
	blocked  atomic.Int64
	wait     atomic.Int64
	timeouts atomic.Int64
}

// WriteQueueStats is a per-server snapshot of application push backpressure.
// Pending counts deferred messages still waiting for the primary queue.
// The other fields are cumulative. Wait sums synchronous wait durations
// and the elapsed time of each completed burst, counted once per burst.
type WriteQueueStats struct {
	Deferred int64
	Pending  int64
	Blocked  int64
	Wait     time.Duration
	Timeouts int64
}

// WriteQueueStats can be queried through an optional interface on NewServer's result.
func (s *server) WriteQueueStats() WriteQueueStats {
	return WriteQueueStats{
		Deferred: s.writes.deferred.Load(),
		Pending:  s.writes.pending.Load(),
		Blocked:  s.writes.blocked.Load(),
		Wait:     time.Duration(s.writes.wait.Load()),
		Timeouts: s.writes.timeouts.Load(),
	}
}

// pushSlow runs under rw.RLock, pinning the connection generation. Finite
// timeouts always apply to the original caller, including no-ACK pushes.
func (c *serverConn) pushSlow(buf buffer.Buffer, noAck bool) error {
	var (
		err     error
		pending *writeBacklog
		s       = c.connMgr.server
		start   = time.Now()
	)
	c.backlogMu.Lock()
	if err := c.checkState(); err != nil {
		c.backlogMu.Unlock()
		return err
	}
	pending = c.backlog.Load()
	if noAck && s.opts.writeTimeout == 0 && (pending == nil || pending.count < maxDeferredWrites) {
		if pending == nil {
			pending = &writeBacklog{done: make(chan struct{})}
			c.backlog.Store(pending)
		}
		pending.items[pending.count] = buf
		pending.count++
		s.writes.deferred.Add(1)
		s.writes.pending.Add(1)
		if pending.count == 1 {
			c.wg2.Go(func() { c.drainBacklog(pending, start) })
		}
		c.backlogMu.Unlock()
		return nil
	}
	c.backlogMu.Unlock()

	s.writes.blocked.Add(1)
	if pending != nil {
		<-pending.done
	}
	err = c.queue.Write(buf)
	s.writes.wait.Add(int64(time.Since(start)))
	if errors.Is(err, errors.ErrWriteTimeout) {
		s.writes.timeouts.Add(1)
	}
	return err
}

// drainBacklog transfers a bounded FIFO into the regular writer queue.
// Never acquire rw here: close waits for done before closing that queue.
func (c *serverConn) drainBacklog(pending *writeBacklog, start time.Time) {
	stats := &c.connMgr.server.writes
	c.backlogMu.Lock()
	for i := 0; i < pending.count; i++ {
		buf := pending.items[i]
		pending.items[i] = nil
		c.backlogMu.Unlock()
		if err := c.queue.Write(buf); err != nil {
			buf.Release()
		}
		stats.pending.Add(-1)
		c.backlogMu.Lock()
	}
	stats.wait.Add(int64(time.Since(start)))
	c.backlog.Store(nil)
	close(pending.done)
	c.backlogMu.Unlock()
}
