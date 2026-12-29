// Package driver contains shared implementation helpers for Due event bus backends.
package driver

import (
	"context"
	"sync"
	"time"

	"github.com/dobyte/due/v2/errors"
)

// Lifetime gates SDK use. Cancel workers first, then wait for all admitted
// operations before releasing any shared connection.
type Lifetime struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	wg     sync.WaitGroup
	once   sync.Once
	err    error
}

// NewLifetime derives a shared cancellation context for a bus.
func NewLifetime(parent context.Context) *Lifetime {
	ctx, cancel := context.WithCancel(parent)
	return &Lifetime{ctx: ctx, cancel: cancel}
}

func (l *Lifetime) Context() context.Context { return l.ctx }

// Begin admits one operation. Every success requires a matching End.
func (l *Lifetime) Begin(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() != nil {
		return errors.ErrIllegalOperation
	}
	l.wg.Add(1)
	return nil
}

func (l *Lifetime) End() { l.wg.Done() }

// Go must be called inside an admitted operation.
func (l *Lifetime) Go(fn func()) { l.wg.Go(fn) }

// Close rejects new operations and calls release once all workers have exited.
func (l *Lifetime) Close(release func() error) error {
	l.once.Do(func() {
		l.mu.Lock()
		l.cancel()
		l.mu.Unlock()
		l.wg.Wait()
		l.err = release()
	})
	return l.err
}

// Connector serializes initialization and limits retries after failed dials.
// Failed attempts must release partial resources before returning.
type Connector struct {
	mu      sync.Mutex
	opening chan struct{}
	ready   bool
	err     error
	retry   time.Time
}

// Open reuses a successful connection or waits for an in-flight attempt.
func (c *Connector) Open(ctx, parent context.Context, connect func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if parent.Err() != nil {
			return errors.ErrIllegalOperation
		}
		c.mu.Lock()
		if c.ready || time.Now().Before(c.retry) {
			err := c.err
			c.mu.Unlock()
			return err
		}
		if pending := c.opening; pending != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-parent.Done():
				return errors.ErrIllegalOperation
			case <-pending:
				continue
			}
		}
		c.opening = make(chan struct{})
		c.mu.Unlock()
		err := connect()
		c.mu.Lock()
		c.ready = err == nil
		c.err = err
		if err != nil {
			c.retry = time.Now().Add(time.Second)
		}
		close(c.opening)
		c.opening = nil
		c.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if parent.Err() != nil {
			return errors.ErrIllegalOperation
		}
		return err
	}
}
