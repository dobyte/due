package quic

import (
	"context"
	"sync"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
	"github.com/quic-go/quic-go"
)

// beginDrain starts the single transport deadline before even the end marker
// can block. Capture only this generation's resources, never the pooled owner.
func beginDrain(q *queue.Queue[buffer.Buffer], qc *quic.Conn, stop <-chan struct{}, timeout time.Duration) (*time.Timer, bool) {
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(timeout, func() {
			_ = qc.CloseWithError(0, "close timeout")
			// The writer may have exited without seeing the marker.
			q.Done(true)
		})
	}
	end := buffer.NewBytes(nil)
	if err := q.WriteContext(context.Background(), end, stop); err != nil {
		end.Release()
		return timer, false
	}
	return timer, true
}

// interrupt closes the transport before the queue owner takes its exclusive
// lock. This wakes both stream writes and producers waiting on qc.Context().
// A second closer may interrupt a graceful drain but never owns its cleanup.
func interrupt(qc *quic.Conn, claimed bool) error {
	if qc != nil {
		_ = qc.CloseWithError(0, "closed")
	}
	if !claimed {
		return errors.ErrConnectionClosed
	}
	return nil
}

// finishTransport waits for actual stream writes, not just marker consumption.
// The original deadline remains armed through FIN and retransmission.
func finishTransport(qc *quic.Conn, stream *quic.Stream, writer *sync.WaitGroup, graceful bool) {
	writer.Wait()
	if graceful {
		_ = stream.Close()
		<-qc.Context().Done()
	}
}
