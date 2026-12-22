// Package grpc implements the microservice transport component on top of the gRPC protocol, and
// provides the creation of servers and clients, connection management and resource release.
package grpc

import (
	"context"
	"sync"
	"time"

	"github.com/dobyte/due/transport/grpc/v2/internal/client"
	"github.com/dobyte/due/transport/grpc/v2/internal/server"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	"github.com/dobyte/due/v2/transport"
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

	// Serialize initialization across targets. Successful calls only load builder.
	initMu      sync.Mutex
	unpublished *client.Builder // Pending discovery setup or cleanup after cancellation.
	initErr     error
	retryAt     time.Time
	retryDelay  time.Duration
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
// dial, the next NewClient initializes discovery without closing live connections.
func (t *Transporter) SetDefaultDiscovery(discovery registry.Discovery) {
	if discovery == nil {
		return
	}
	t.initMu.Lock()
	defer t.initMu.Unlock()
	if t.ctx.Err() != nil || t.opts.client.Discovery != nil {
		return
	}
	t.opts.client.Discovery = discovery
	// The next NewClient initializes discovery under the same retry policy.
	// Keep the existing builder and its live connections throughout.
	t.unpublished = t.builder.Swap(nil)
}

// NewServer creates a microservice server.
func (t *Transporter) NewServer() (transport.Server, error) {
	return server.NewServer(&t.opts.server)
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
	b := t.builder.Load()
	if b == nil {
		var err error
		if b, err = t.initBuilder(); err != nil {
			return nil, err
		}
	}

	cc, err := b.Build(target)
	if err != nil {
		return nil, err
	}

	return client.NewClient(cc), nil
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
		b = t.unpublished
	}
	t.unpublished = nil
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

	var (
		err error
		b   = t.unpublished
	)
	if b == nil {
		b, err = client.NewBuilder(t.ctx, &t.opts.client)
	} else {
		err = b.StartDiscovery(t.opts.client.Discovery)
	}
	if t.ctx.Err() != nil {
		t.unpublished = b
		return nil, errors.ErrClientClosed
	}
	if err != nil {
		t.initErr = err
		// Measure from completion so a slow failed attempt still gets a full cooldown.
		t.retryDelay = min(maxRetryDelay, max(initialRetryDelay, 2*t.retryDelay))
		t.retryAt = time.Now().Add(t.retryDelay)
		return nil, err
	}

	t.initErr = nil
	t.retryDelay = 0
	t.unpublished = nil
	t.builder.Store(b)
	return b, nil
}
