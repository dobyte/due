package nats

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/dobyte/due/v2/log"
	"github.com/nats-io/nats.go"
)

type subscription struct {
	eb      *Eventbus
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	channel string
	balance bool
	handler eventbus.ReliableEventHandler
}

func (s *subscription) matches(channel string) bool {
	if s.channel == channel {
		return true
	}
	for pattern := s.channel; pattern != "" && channel != ""; {
		if pattern == ">" {
			return true
		}
		token, rest, _ := strings.Cut(pattern, ".")
		value, next, _ := strings.Cut(channel, ".")
		if token != "*" && token != value {
			return false
		}
		if rest == "" {
			return next == ""
		}
		pattern, channel = rest, next
	}
	return false
}

func (s *subscription) Unsubscribe(ctx context.Context) error {
	s.cancel()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *subscription) open(parent context.Context) (*nats.Subscription, *nats.Msg, error) {
	ctx, cancel := context.WithTimeout(parent, s.eb.opts.timeout)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	conn, err := s.eb.connection(ctx)
	if err != nil {
		return nil, nil, err
	}
	// Borrowed connections without per-subscription errors require a
	// serialized SUB / PONG pair. Never modify the owner's error callback.
	select {
	case s.eb.setup <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	defer func() { <-s.eb.setup }()
	if err = s.prepareHandshake(ctx, conn); err != nil {
		return nil, nil, err
	}
	var (
		sub    *nats.Subscription
		before = conn.LastError()
	)
	if s.balance {
		sub, err = conn.QueueSubscribeSync(s.channel, "queue")
	} else {
		sub, err = conn.SubscribeSync(s.channel)
	}
	if err != nil {
		return nil, nil, err
	}
	if err = conn.FlushWithContext(ctx); err == nil {
		err = s.rejection(conn, before)
	}
	if err != nil {
		_ = sub.Unsubscribe()
		return nil, nil, err
	}
	// NextMsg checks the subscription's permission error before consuming.
	// Preserve an event that arrived between SUB and PONG.
	first, err := sub.NextMsg(0)
	if err != nil && !errors.Is(err, nats.ErrTimeout) {
		_ = sub.Unsubscribe()
		return nil, nil, err
	}
	s.eb.setBinding(s, conn, false)
	return sub, first, nil
}

// The SDK stores a connection-wide sentinel for every quota rejection.
// A lower local count is not proof of a free slot. Start a fresh handshake
// only on an idle owned connection, never interrupt another subscription.
func (s *subscription) prepareHandshake(ctx context.Context, conn *nats.Conn) error {
	if !errors.Is(conn.LastError(), nats.ErrMaxSubscriptionsExceeded) {
		return nil
	}
	if s.eb.opts.conn != nil || conn.NumSubscriptions() != 0 {
		return nats.ErrMaxSubscriptionsExceeded
	}
	status := conn.StatusChanged(nats.CONNECTED, nats.CLOSED)
	defer conn.RemoveStatusListener(status)
	if err := conn.ForceReconnect(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case state := <-status:
		if state != nats.CONNECTED || !conn.IsConnected() {
			return nats.ErrConnectionClosed
		}
		return conn.LastError()
	}
}

func (s *subscription) rejection(conn *nats.Conn, before error) error {
	err := conn.LastError()
	if errors.Is(err, nats.ErrMaxSubscriptionsExceeded) {
		return err
	}
	if err == nil || err == before {
		return nil
	}
	if conn.Opts.PermissionErrOnSubscribe || !errors.Is(err, nats.ErrPermissionViolation) {
		return nil
	}
	text := err.Error()
	if !strings.Contains(text, `Subscription to "`+s.channel+`"`) {
		return nil
	}
	if s.balance && strings.Contains(text, `using queue "queue"`) ||
		!s.balance && !strings.Contains(text, "using queue ") {
		return err
	}
	return nil
}

func (s *subscription) run(sub *nats.Subscription, first *nats.Msg) {
	defer close(s.done)
	defer s.eb.setBinding(s, nil, true)
	defer s.cancel()
	for {
		err := s.receive(sub, first)
		if s.ctx.Err() != nil {
			return
		}
		// The same connection can reject a replayed subscription. Keep
		// matching publishers waiting until a fresh handshake succeeds.
		s.eb.setBinding(s, nil, false)
		log.Warnf("NATS subscription %s interrupted: %v", s.channel, err)
		if s.eb.opts.conn != nil && s.eb.opts.conn.IsClosed() {
			return
		}
		for delay := time.Second; ; delay = min(10*time.Second, 2*delay) {
			sub, first, err = s.open(s.ctx)
			if err == nil {
				break
			}
			log.Warnf("restore NATS subscription %s: %v", s.channel, err)
			if (s.eb.opts.conn != nil && s.eb.opts.conn.IsClosed()) || !driver.Wait(s.ctx, delay) {
				return
			}
		}
	}
}

func (s *subscription) receive(sub *nats.Subscription, msg *nats.Msg) error {
	var (
		worker driver.DeliveryWorker
		// NextMsg also observes the SDK subscription error channel on reconnect.
		stop = sync.OnceFunc(func() { _ = sub.Unsubscribe() })
	)
	defer worker.Close()
	defer stop()
	defer context.AfterFunc(s.ctx, stop)()
	for s.ctx.Err() == nil {
		if msg == nil {
			var err error
			msg, err = sub.NextMsg(time.Hour)
			if errors.Is(err, nats.ErrTimeout) {
				continue
			}
			if errors.Is(err, nats.ErrSlowConsumer) {
				log.Warnf("slow NATS consumer on %s", s.channel)
				continue
			}
			if err != nil {
				return err
			}
		}
		subject := msg.Subject
		event, err := driver.Decode(msg.Data)
		msg = nil
		if err == nil && (subject != s.eb.doMakeChannel(event.Topic) || !s.matches(subject)) {
			err = errors.ErrInvalidMessage
		}
		if err != nil {
			log.Errorf("invalid NATS event: %v", err)
			continue
		}
		_ = worker.Deliver(s.ctx, s.handler, event, 1)
	}
	return s.ctx.Err()
}
