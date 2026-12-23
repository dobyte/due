// Package grpc implements the microservice transport component on top of the gRPC protocol, and
// provides the creation of servers and clients, connection management and resource release.
package grpc

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/dobyte/due/transport/grpc/v2/internal/client"
	"github.com/dobyte/due/transport/grpc/v2/internal/server"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	"github.com/dobyte/due/v2/transport"
	"github.com/dobyte/due/v2/utils/xreflect"
	"github.com/petermattis/goid"
	"go.uber.org/atomic"
)

const (
	name              = "grpc"
	initialRetryDelay = time.Second
	maxRetryDelay     = 30 * time.Second
)

// Transporter is a microservice transporter that creates servers and clients and manages the
// lifecycle of client connections.
type Transporter struct {
	opts    *options
	ctx     context.Context
	cancel  context.CancelFunc
	builder atomic.Pointer[client.Builder]

	// Only bookkeeping runs under initMu. Discovery callbacks may reenter.
	initMu           sync.Mutex
	pendingDiscovery atomic.Bool
	initializing     *initRound
	closing          *initRound
	waitingID        bool
	recovering       bool
	initErr          error
	retryAt          time.Time
	retryDelay       time.Duration
}

// The public API has no context argument for identifying synchronous reentry.
// Only the slow initialization and shutdown paths need an owner.
type initRound struct {
	owner int64
	done  chan struct{}
	err   error
}

// NewTransporter returns a new transporter configured with the given options.
func NewTransporter(opts ...Option) *Transporter {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Transporter{opts: o, ctx: ctx, cancel: cancel}
}

// Name returns the transporter component name.
func (t *Transporter) Name() string {
	return name
}

// SetDefaultDiscovery sets discovery if none was configured. After a direct
// dial, pending instance IDs trigger discovery automatically. Otherwise the
// next non-literal target initializes discovery without interrupting direct dials.
func (t *Transporter) SetDefaultDiscovery(discovery registry.Discovery) {
	if xreflect.IsNil(discovery) {
		return
	}
	t.initMu.Lock()
	defer t.initMu.Unlock()
	if t.ctx.Err() != nil || !xreflect.IsNil(t.opts.client.Discovery) {
		return
	}
	t.opts.client.Discovery = discovery
	// Keep the original builder published so literal addresses need not
	// wait for a slow discovery call or its retry cooldown.
	t.pendingDiscovery.Store(t.builder.Load() != nil)
	if t.waitingID {
		t.startRecoveryLocked()
	}
}

// NewServer binds the listening socket and returns a microservice server.
// Call Stop even if Start is never called to release the reserved address.
func (t *Transporter) NewServer() (transport.Server, error) {
	s, err := server.NewServer(&t.opts.server)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// NewClient creates a microservice client.
// After an initialization failure, calls return the last error until the next retry is due.
// The first call after the delay retries initialization, with exponential backoff from 1s to 30s.
//
// The target may take one of the following forms:
//
//	direct://127.0.0.1:8011                         direct connection by address
//	direct://711baf8d-8a06-11ef-b7df-f4f19e1f0070   direct connection by instance ID
//	discovery://service_name                        service discovery by service name
func (t *Transporter) NewClient(target string) (transport.Client, error) {
	if t.ctx.Err() != nil {
		return nil, errors.ErrClientClosed
	}
	b := t.builder.Load()
	for b == nil || (t.pendingDiscovery.Load() && !client.LiteralTarget(target)) {
		var err error
		if b, err = t.initBuilder(); err != nil {
			return nil, err
		}
	}

	cc, err := b.Build(target)
	if err != nil {
		return nil, err
	}

	if !b.DiscoveryReady() && client.InstanceTarget(target) {
		t.initMu.Lock()
		t.waitingID = true
		if t.pendingDiscovery.Load() {
			t.startRecoveryLocked()
		}
		t.initMu.Unlock()
	}
	if t.ctx.Err() != nil {
		return nil, errors.ErrClientClosed
	}
	return client.NewClient(cc), nil
}

// A caller may keep using an instance client without calling NewClient again.
// Share the normal retry window with foreground calls. Close cancels both.
func (t *Transporter) startRecoveryLocked() {
	if t.recovering || t.ctx.Err() != nil {
		return
	}
	t.recovering = true
	go func() {
		for t.ctx.Err() == nil {
			if _, err := t.initBuilder(); err == nil {
				return
			}
			t.initMu.Lock()
			delay := time.Until(t.retryAt)
			t.initMu.Unlock()
			select {
			case <-t.ctx.Done():
				return
			case <-time.After(delay):
			}
		}
	}()
}

// Close cancels initialization and closes published connections. A discovery
// callback can itself call Close, so its caller owns any late result.
// Concurrent callers wait for channel shutdown. Only the initiating caller
// joins native callbacks. Channel cleanup has a 250 ms budget. Stopping
// discovery runs in parallel with a separate one-second budget. Late SDK
// cleanup can finish asynchronously after the initiator reports a timeout.
func (t *Transporter) Close() error {
	if t.cancel == nil {
		return nil
	}
	t.initMu.Lock()
	if r := t.closing; r != nil {
		t.initMu.Unlock()
		if r.owner != goid.Get() {
			<-r.done
		}
		return nil
	}
	var (
		b *client.Builder
		r = &initRound{owner: goid.Get(), done: make(chan struct{})}
	)
	t.closing = r
	t.cancel()
	b = t.builder.Swap(nil)
	t.initMu.Unlock()
	if b == nil {
		close(r.done)
		return nil
	}
	return b.CloseAndNotify(r.done)
}

func (t *Transporter) initBuilder() (*client.Builder, error) {
	t.initMu.Lock()
	if t.ctx.Err() != nil {
		t.initMu.Unlock()
		return nil, errors.ErrClientClosed
	}
	var (
		err    error
		failed registry.Watcher
		r      *initRound
		opts   client.Options
		b      = t.builder.Load()
		fresh  = b == nil
	)
	if !fresh && !t.pendingDiscovery.Load() {
		t.initMu.Unlock()
		return b, nil
	}
	if r := t.initializing; r != nil {
		t.initMu.Unlock()
		if r.owner == goid.Get() {
			return nil, errors.New("recursive grpc client initialization")
		}
		select {
		case <-r.done:
			if r.err != nil {
				return nil, r.err
			}
			if ready := t.builder.Load(); ready != nil {
				return ready, nil
			}
		case <-t.ctx.Done():
		}
		return nil, errors.ErrClientClosed
	}
	if t.initErr != nil && time.Now().Before(t.retryAt) {
		err := t.initErr
		t.initMu.Unlock()
		return nil, err
	}

	r = &initRound{owner: goid.Get(), done: make(chan struct{})}
	opts = t.opts.client
	t.initializing = r
	t.initMu.Unlock()

	if fresh {
		b, err = client.NewBuilder(t.ctx, &opts)
	}
	if err == nil {
		failed, err = b.StartDiscovery(opts.Discovery)
	}

	t.initMu.Lock()
	switch {
	case t.ctx.Err() != nil:
		err = errors.ErrClientClosed
	case err != nil:
		t.initErr = err
		t.retryDelay = min(maxRetryDelay, max(initialRetryDelay, 2*t.retryDelay))
		t.retryAt = time.Now().Add(t.retryDelay)
	default:
		t.initErr = nil
		t.retryDelay = 0
		// SetDefaultDiscovery may have raced with the first builder creation.
		// Publish the pending bit before exposing a direct-only builder.
		t.pendingDiscovery.Store(!b.DiscoveryReady() && !xreflect.IsNil(t.opts.client.Discovery))
		t.builder.Store(b)
	}
	r.err = err
	t.initializing = nil
	close(r.done)
	t.initMu.Unlock()

	if err != nil {
		if fresh && b != nil {
			_ = b.Close()
		}
		if failed != nil {
			if stopErr := client.StopWatcher(failed); stopErr != nil {
				return nil, fmt.Errorf("%w (stop watcher: %w)", err, stopErr)
			}
		}
		return nil, err
	}
	return b, nil
}
