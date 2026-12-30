package drpc

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
)

const (
	addressGrace  = 30 * time.Second
	retireRetry   = time.Second
	retireTimeout = 3 * time.Second
)

type cachedClient[T any] struct {
	client *T
	rpc    *Client
	timer  *time.Timer // Accessed only under Builder.mu.
}

type retirement struct {
	done chan struct{}
	err  error
}

// Builder shares one lazy connection pool per address. Cache hits do not
// acquire the mutex used to coordinate discovery, publication and shutdown.
type Builder[T any] struct {
	ctx     context.Context
	cancel  context.CancelFunc
	opts    *ClientOptions
	wrap    func(*Client) *T
	sfg     singleflight.Group
	clients sync.Map // address -> *cachedClient[T]
	stopped atomic.Bool

	mu          sync.Mutex
	addresses   map[string]struct{} // nil until the first successful snapshot
	addressPeak int                 // High-water mark since the last map replacement.
	retiring    map[string]*retirement
}

func NewBuilder[T any](opts *ClientOptions, wrap func(*Client) *T) *Builder[T] {
	ctx, cancel := context.WithCancel(context.Background())
	return &Builder[T]{
		ctx: ctx, cancel: cancel, opts: opts, wrap: wrap,
		retiring: make(map[string]*retirement),
	}
}

// Build reuses a cached client or joins the current dial for addr.
func (b *Builder[T]) Build(addr string) (*T, error) {
	if b.stopped.Load() {
		return nil, errors.ErrClientClosed
	}
	if v, ok := b.clients.Load(addr); ok {
		return v.(*cachedClient[T]).client, nil
	}
	v, err, _ := b.sfg.Do(addr, func() (any, error) {
		return b.build(addr)
	})
	if err != nil {
		return nil, err
	}
	return v.(*T), nil
}

func (b *Builder[T]) build(addr string) (*T, error) {
	b.mu.Lock()
	if b.stopped.Load() {
		b.mu.Unlock()
		return nil, errors.ErrClientClosed
	}
	if v, ok := b.clients.Load(addr); ok {
		b.mu.Unlock()
		return v.(*cachedClient[T]).client, nil
	}
	old := b.retiring[addr]
	b.mu.Unlock()

	// A restored address must not overtake its previous writer.
	if old != nil {
		select {
		case <-old.done:
		case <-b.ctx.Done():
			return nil, errors.ErrClientClosed
		}
	}
	rpc, err := NewClient(addr, b.opts)
	if err != nil {
		return nil, err
	}
	if err = rpc.Establish(b.ctx); err != nil {
		_ = rpc.Close()
		if b.stopped.Load() {
			return nil, errors.ErrClientClosed
		}
		return nil, err
	}
	entry := &cachedClient[T]{client: b.wrap(rpc), rpc: rpc}
	b.mu.Lock()
	if b.stopped.Load() {
		b.mu.Unlock()
		_ = rpc.Close()
		return nil, errors.ErrClientClosed
	}
	b.clients.Store(addr, entry)
	// The address may have disappeared while Establish was in progress.
	if _, ok := b.addresses[addr]; b.addresses != nil && !ok {
		b.schedule(addr, entry, addressGrace)
	}
	b.mu.Unlock()
	return entry.client, nil
}

// UpdateEndpoints applies a full discovery snapshot. Only disappearance of
// the last instance sharing an address starts the grace period.
func (b *Builder[T]) UpdateEndpoints(eps map[string]*endpoint.Endpoint) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped.Load() {
		return
	}
	// Only publication and discovery read this set, both under mu. Track
	// the peak so gradual scale-down also releases a large backing map.
	if b.addresses == nil || (b.addressPeak >= 64 && len(eps) < b.addressPeak/4) {
		b.addresses = make(map[string]struct{}, len(eps))
		b.addressPeak = len(eps)
	} else {
		clear(b.addresses)
	}
	for _, ep := range eps {
		b.addresses[ep.Address()] = struct{}{}
	}
	b.addressPeak = max(b.addressPeak, len(b.addresses))
	b.clients.Range(func(key, value any) bool {
		var (
			addr  = key.(string)
			entry = value.(*cachedClient[T])
		)
		if _, ok := b.addresses[addr]; ok {
			entry.stopTimer()
		} else if entry.timer == nil {
			b.schedule(addr, entry, addressGrace)
		}
		return true
	})
}

func (e *cachedClient[T]) stopTimer() {
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
}

// schedule runs under mu. A stopped timer may already be waiting for mu, so
// check its identity before acting on a later disappearance of the address.
func (b *Builder[T]) schedule(addr string, entry *cachedClient[T], delay time.Duration) {
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		b.mu.Lock()
		if entry.timer != timer {
			b.mu.Unlock()
			return
		}
		if !entry.rpc.tryRetire() {
			b.schedule(addr, entry, retireRetry)
			b.mu.Unlock()
			return
		}
		entry.timer = nil
		r := &retirement{done: make(chan struct{})}
		b.retiring[addr] = r
		b.clients.Delete(addr)
		b.mu.Unlock()

		ctx, cancel := context.WithTimeout(b.ctx, retireTimeout)
		r.err = entry.rpc.Drain(ctx)
		cancel()
		_ = entry.rpc.Close()
		if r.err != nil && b.ctx.Err() == nil {
			log.Warnf("drain removed endpoint %s failed: %v", addr, r.err)
		}
		b.mu.Lock()
		delete(b.retiring, addr)
		close(r.done)
		b.mu.Unlock()
	})
	entry.timer = timer
}

// Drain ends admission and waits for each writer exactly once, including
// clients already being retired. Producers must have stopped before Drain.
func (b *Builder[T]) Drain(ctx context.Context) error {
	var group errgroup.Group
	b.mu.Lock()
	if b.stopped.Swap(true) {
		b.mu.Unlock()
		return errors.ErrClientClosed
	}
	b.clients.Range(func(key, value any) bool {
		entry := value.(*cachedClient[T])
		entry.stopTimer()
		group.Go(func() error {
			if err := entry.rpc.Drain(ctx); err != nil {
				return fmt.Errorf("drain endpoint %v: %w", key, err)
			}
			return nil
		})
		return true
	})
	for addr, r := range b.retiring {
		group.Go(func() error {
			select {
			case <-r.done:
				if r.err != nil {
					return fmt.Errorf("drain endpoint %s: %w", addr, r.err)
				}
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}
	b.mu.Unlock()
	return group.Wait()
}

// Close interrupts outstanding dials, producers and retirements. It does not
// wait for RPCs to finish or start new drains.
func (b *Builder[T]) Close() error {
	b.mu.Lock()
	if b.ctx.Err() != nil {
		b.mu.Unlock()
		return nil
	}
	b.stopped.Store(true)
	b.cancel()
	var (
		clients []*Client
		wait    []chan struct{}
	)
	b.clients.Range(func(key, value any) bool {
		entry := value.(*cachedClient[T])
		entry.stopTimer()
		b.clients.Delete(key)
		clients = append(clients, entry.rpc)
		return true
	})
	for _, r := range b.retiring {
		wait = append(wait, r.done)
	}
	b.addresses = nil
	b.mu.Unlock()

	var firstErr error
	for _, rpc := range clients {
		if err := rpc.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, done := range wait {
		<-done
	}
	return firstErr
}
