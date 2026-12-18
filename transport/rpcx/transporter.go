package rpcx

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/dobyte/due/transport/rpcx/v2/internal/client"
	"github.com/dobyte/due/transport/rpcx/v2/internal/logger"
	"github.com/dobyte/due/transport/rpcx/v2/internal/server"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	"github.com/dobyte/due/v2/transport"
	"go.uber.org/atomic"
)

const (
	name              = "rpcx"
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

	// Serialize initialization across targets. Successful calls only load builder.
	initMu     sync.Mutex
	retired    *client.Builder // A builder completed during cancellation. Close owns its cleanup.
	initErr    error
	retryAt    time.Time
	retryDelay time.Duration
}

var _ transport.Transporter = &Transporter{}

// NewTransporter returns a new transporter configured with the given options.
func NewTransporter(opts ...Option) *Transporter {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	logger.InitLogger()

	ctx, cancel := context.WithCancel(context.Background())
	return &Transporter{opts: o, ctx: ctx, cancel: cancel}
}

// Name returns the transporter component name.
func (t *Transporter) Name() string {
	return name
}

// SetDefaultDiscovery sets the default service discovery component.
//
// It only takes effect when the client has no discovery component configured yet.
func (t *Transporter) SetDefaultDiscovery(discovery registry.Discovery) {
	if t.opts.client.Discovery == nil {
		t.opts.client.Discovery = discovery
	}
}

// NewServer creates a transport server.
func (t *Transporter) NewServer() (transport.Server, error) {
	return server.NewServer(&t.opts.server)
}

// NewClient creates a transport client.
// After an initialization failure, calls return the last error until the next retry is due.
// The first call after the delay retries initialization, with exponential backoff from 1s to 30s.
//
// The target may take one of the following forms:
//
//	direct://127.0.0.1:8011                         direct connection by address
//	direct://711baf8d-8a06-11ef-b7df-f4f19e1f0070   direct connection by instance ID
//	discovery://service_name                        service discovery by service name
func (t *Transporter) NewClient(target string) (transport.Client, error) {
	b := t.builder.Load()
	if b == nil {
		var err error
		if b, err = t.initBuilder(); err != nil {
			return nil, err
		}
	}

	cli, err := b.Build(target)
	if err != nil {
		return nil, err
	}

	return client.NewClient(cli), nil
}

// Close cancels pending initialization and permanently closes the client side of the transporter.
func (t *Transporter) Close() error {
	if t.cancel == nil || t.ctx.Err() != nil {
		return nil
	}
	t.cancel()
	t.initMu.Lock()
	b := t.builder.Swap(nil)
	if b == nil {
		b = t.retired
	}
	t.retired = nil
	t.initMu.Unlock()

	// Stop and connection callbacks may call NewClient on this transporter.
	if b != nil {
		return b.Close()
	}
	return nil
}

func (t *Transporter) initBuilder() (*client.Builder, error) {
	// A cancelled discovery call may still be unwinding under initMu.
	if t.ctx.Err() != nil {
		return nil, errors.ErrClientClosed
	}
	b, err := t.tryInitBuilder()
	if err != nil && b != nil {
		// Record the cooldown before Stop can reenter NewClient.
		if stopErr := b.Close(); stopErr != nil {
			return nil, fmt.Errorf("%w (stop watcher: %w)", err, stopErr)
		}
		return nil, err
	}
	return b, err
}

// tryInitBuilder returns a partially initialized builder on failure for cleanup outside initMu.
func (t *Transporter) tryInitBuilder() (*client.Builder, error) {
	t.initMu.Lock()
	defer t.initMu.Unlock()

	if t.ctx.Err() != nil {
		return nil, errors.ErrClientClosed
	}
	if b := t.builder.Load(); b != nil {
		return b, nil
	}
	if t.initErr != nil && time.Now().Before(t.retryAt) {
		return nil, t.initErr
	}

	b, err := client.NewBuilder(t.ctx, &t.opts.client)
	if err == nil {
		err = b.InitDiscovery()
	}
	if t.ctx.Err() != nil {
		t.retired = b
		return nil, errors.ErrClientClosed
	}
	if err != nil {
		t.initErr = err
		// Measure from completion so a slow failed attempt still gets a full cooldown.
		t.retryDelay = min(maxRetryDelay, max(initialRetryDelay, 2*t.retryDelay))
		t.retryAt = time.Now().Add(t.retryDelay)
		return b, err
	}

	t.initErr = nil
	t.builder.Store(b)
	return b, nil
}
