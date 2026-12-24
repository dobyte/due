package nats

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/dobyte/due/v2/log"
	"github.com/nats-io/nats.go"
)

// The SDK reuses the Conn pointer on reconnect. A successful dial alone
// does not confirm that the server accepted its replayed SUB commands.
type replayState struct {
	conn     *nats.Conn
	verified atomic.Uint64
	rejected atomic.Uint64 // quota failure applies only to the affected reconnect
	check    chan struct{}
}

func (b *Eventbus) watchReconnects(conn *nats.Conn) {
	r := &replayState{conn: conn, check: make(chan struct{}, 1)}
	status := conn.StatusChanged(nats.CONNECTED, nats.CLOSED)
	r.verified.Store(conn.Stats().Reconnects)
	b.replay.Store(r)
	b.life.Go(func() {
		defer conn.RemoveStatusListener(status)
		b.monitorReplay(r, status)
	})
}

func (b *Eventbus) replayStatus(conn *nats.Conn) (bool, error) {
	r := b.replay.Load()
	if r == nil || r.conn != conn || !conn.IsConnected() {
		return false, nil
	}
	epoch := conn.Stats().Reconnects
	if r.verified.Load() == epoch {
		return true, nil
	}
	if r.rejected.Load() == epoch {
		return false, nats.ErrMaxSubscriptionsExceeded
	}
	// Status notifications are best effort. A publisher can also wake the
	// monitor if a rapid series of reconnects coalesced notifications.
	select {
	case r.check <- struct{}{}:
	default:
	}
	return false, nil
}

func (b *Eventbus) monitorReplay(r *replayState, status <-chan nats.Status) {
	var (
		ctx   = b.life.Context()
		conn  = r.conn
		delay = time.Second
	)
	for ctx.Err() == nil && !conn.IsClosed() {
		select {
		case <-ctx.Done():
			return
		case state := <-status:
			if state == nats.CLOSED {
				return
			}
		case <-r.check:
		}
		for conn.IsConnected() && ctx.Err() == nil {
			epoch := conn.Stats().Reconnects
			if epoch == r.verified.Load() || epoch == r.rejected.Load() {
				break
			}
			err := b.verifyReplay(ctx, conn)
			if !conn.IsConnected() || epoch != conn.Stats().Reconnects {
				continue
			}
			quota := errors.Is(err, nats.ErrMaxSubscriptionsExceeded)
			b.mu.Lock()
			if quota {
				r.rejected.Store(epoch)
			}
			if err == nil {
				r.verified.Store(epoch)
				delay = time.Second
			}
			b.notifyLocked()
			b.mu.Unlock()
			if err == nil {
				break
			}
			log.Warnf("NATS subscription replay unconfirmed: %v", err)
			// The SDK reports quota violations for the connection, without
			// identifying the rejected SID. Only the owner can replay all SUBs.
			if quota && (b.opts.conn != nil || conn.NumSubscriptions() == 0) {
				break
			}
			if !driver.Wait(ctx, delay) {
				return
			}
			delay = min(2*delay, 30*time.Second)
			if quota && conn.IsConnected() && conn.Stats().Reconnects == epoch && conn.NumSubscriptions() > 0 {
				if err := conn.ForceReconnect(); err != nil {
					r.rejected.Store(0)
					log.Warnf("retry NATS subscription replay: %v", err)
				}
			}
		}
	}
}

// Serialize the flush with ordinary SUB handshakes on this bus.
func (b *Eventbus) verifyReplay(parent context.Context, conn *nats.Conn) error {
	ctx, cancel := context.WithTimeout(parent, b.opts.timeout)
	defer cancel()
	select {
	case b.setup <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-b.setup }()
	if err := conn.FlushWithContext(ctx); err != nil {
		return err
	}
	if errors.Is(conn.LastError(), nats.ErrMaxSubscriptionsExceeded) {
		return nats.ErrMaxSubscriptionsExceeded
	}
	return nil
}
