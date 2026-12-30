package link

import (
	"context"
	"sync"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
)

type watchGroup struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	active int
	idle   chan struct{}
	err    error
}

func newWatchGroup(parent context.Context) *watchGroup {
	ctx, cancel := context.WithCancel(parent)
	return &watchGroup{ctx: ctx, cancel: cancel}
}

// Account for a subscription before opening it, including an open racing Close.
func (g *watchGroup) begin() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ctx.Err() != nil {
		return false
	}
	if g.active == 0 {
		g.idle = make(chan struct{})
	}
	g.active++
	return true
}

func (g *watchGroup) finish(err error) {
	g.mu.Lock()
	if g.err == nil {
		g.err = err
	}
	g.active--
	if g.active == 0 {
		close(g.idle)
	}
	g.mu.Unlock()
}

// Call after cancel. A broken third-party Stop must not stall shutdown forever.
func (g *watchGroup) wait() error {
	return g.waitContext(context.Background())
}

func (g *watchGroup) waitContext(ctx context.Context) error {
	g.mu.Lock()
	idle := g.idle
	g.mu.Unlock()
	if idle == nil {
		return nil
	}
	select {
	case <-idle:
		return g.err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(3 * time.Second):
		return context.DeadlineExceeded
	}
}

type subscription[T any] interface {
	Next() ([]*T, error)
	Stop() error
}

func startWatch[T any, W subscription[T]](g *watchGroup, open func(context.Context) (W, error), apply func([]*T)) {
	if !g.begin() {
		return
	}
	ctx, cancel := context.WithTimeout(g.ctx, 3*time.Second)
	watcher, err := open(ctx)
	cancel()
	if err != nil {
		g.finish(nil)
		if g.ctx.Err() == nil {
			log.Fatalf("open linker watch failed: %v", err)
		}
		return
	}

	// Next has no context. Actively unblock it and join the same Stop on
	// normal exit, cancellation and explicit Close.
	var (
		stop   = sync.OnceValue(watcher.Stop)
		detach = context.AfterFunc(g.ctx, func() { stop() })
	)
	go func() {
		defer func() {
			detach()
			g.finish(stop())
		}()
		for g.ctx.Err() == nil {
			batch, err := watcher.Next()
			if g.ctx.Err() != nil || errors.Is(err, errors.ErrWatcherStopped) || errors.Is(err, context.Canceled) {
				return
			}
			if err != nil {
				select {
				case <-g.ctx.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
				continue
			}
			apply(batch)
		}
	}()
}
