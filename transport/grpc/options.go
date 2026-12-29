package grpc

import (
	"context"
	"time"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/ch"
	"github.com/dobyte/due/transport/grpc/v2/internal/client"
	"github.com/dobyte/due/transport/grpc/v2/internal/server"
	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/def"
	"github.com/dobyte/due/v2/etc"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc"
)

const (
	defaultServerAddr     = ":0"               // Default server address
	defaultClientDispatch = cluster.RoundRobin // Default client request dispatch (load balancing) strategy
)

const (
	defaultServerShutdownTimeoutKey   = "etc.transport.grpc.server.shutdownTimeout"
	defaultServerAddrKey              = "etc.transport.grpc.server.addr"
	defaultServerExposeKey            = "etc.transport.grpc.server.expose"
	defaultServerKeyFileKey           = "etc.transport.grpc.server.keyFile"
	defaultServerCertFileKey          = "etc.transport.grpc.server.certFile"
	defaultClientCAFileKey            = "etc.transport.grpc.client.caFile"
	defaultClientServerNameKey        = "etc.transport.grpc.client.serverName"
	defaultClientDispatchKey          = "etc.transport.grpc.client.dispatch"
	defaultClientEmptySnapshotWaitKey = "etc.transport.grpc.client.emptySnapshotWait"
	defaultClientConcurrencyLimitKey  = "etc.transport.grpc.client.concurrencyLimit"
	defaultClientQueueTimeoutKey      = "etc.transport.grpc.client.queueTimeout"
)

// Dispatch is the request dispatch strategy.
type Dispatch = def.Dispatch

const (
	Random             = def.Random             // Random
	RoundRobin         = def.RoundRobin         // Round-robin
	WeightedRoundRobin = def.WeightedRoundRobin // Weighted round-robin
	ConsistentHash     = def.ConsistentHash     // Consistent hash
)

type Option func(o *options)

type options struct {
	server server.Options
	client client.Options
}

func defaultOptions() *options {
	opts := &options{}
	opts.server.Addr = etc.Get(defaultServerAddrKey, defaultServerAddr).String()
	opts.server.ShutdownTimeout = etc.Get(defaultServerShutdownTimeoutKey, 5*time.Second).Duration()
	opts.server.Expose = etc.Get(defaultServerExposeKey).Bool()
	opts.server.KeyFile = etc.Get(defaultServerKeyFileKey).String()
	opts.server.CertFile = etc.Get(defaultServerCertFileKey).String()
	opts.client.CAFile = etc.Get(defaultClientCAFileKey).String()
	opts.client.ServerName = etc.Get(defaultClientServerNameKey).String()
	opts.client.Dispatch = Dispatch(etc.Get(defaultClientDispatchKey, defaultClientDispatch).String())
	opts.client.EmptySnapshotWait = etc.Get(defaultClientEmptySnapshotWaitKey).Duration()
	opts.client.ConcurrencyLimit = etc.Get(defaultClientConcurrencyLimitKey).Int()
	opts.client.QueueTimeout = etc.Get(defaultClientQueueTimeoutKey).Duration()

	return opts
}

// WithServerAddr sets the server listening address.
func WithServerAddr(addr string) Option {
	return func(o *options) { o.server.Addr = addr }
}

// WithServerExpose sets whether to expose the internal communication address to the public network.
func WithServerExpose(expose bool) Option {
	return func(o *options) { o.server.Expose = expose }
}

// WithServerShutdownTimeout limits graceful draining before forcing connections
// closed. The default is five seconds. A non-positive timeout waits indefinitely.
func WithServerShutdownTimeout(timeout time.Duration) Option {
	return func(o *options) { o.server.ShutdownTimeout = timeout }
}

// WithServerCredentials sets the server certificate and key.
func WithServerCredentials(certFile, keyFile string) Option {
	return func(o *options) { o.server.CertFile, o.server.KeyFile = certFile, keyFile }
}

// WithServerOptions sets the server options.
func WithServerOptions(opts ...grpc.ServerOption) Option {
	return func(o *options) { o.server.ServerOpts = opts }
}

// WithClientCredentials sets the client certificate and the server name to verify.
func WithClientCredentials(caFile string, serverName string) Option {
	return func(o *options) { o.client.CAFile, o.client.ServerName = caFile, serverName }
}

// WithHashKey selects the routing key for ConsistentHash. An empty key
// falls back to the full RPC method name.
func WithHashKey(ctx context.Context, key string) context.Context {
	return ch.WithHashKey(ctx, key)
}

// WithClientDispatch sets the client request dispatch (load balancing) strategy.
func WithClientDispatch(dispatch Dispatch) Option {
	return func(o *options) { o.client.Dispatch = dispatch }
}

// WithClientDiscovery sets the client service discovery component.
func WithClientDiscovery(discovery registry.Discovery) Option {
	return func(o *options) { o.client.Discovery = discovery }
}

// WithClientDialOptions sets the client dial options. Local resolvers supplied
// with grpc.WithResolvers take precedence over Due resolvers of the same scheme.
func WithClientDialOptions(opts ...grpc.DialOption) Option {
	return func(o *options) { o.client.DialOpts = opts }
}

// WithClientEmptySnapshotWait allows unary calls to wait for a previously
// resolved target when the whole registry snapshot becomes empty. The window
// starts at withdrawal. Explicit per-call WaitForReady options take precedence.
// A non-positive duration disables the wait (default).
func WithClientEmptySnapshotWait(wait time.Duration) Option {
	return func(o *options) { o.client.EmptySnapshotWait = wait }
}

// WithClientConcurrencyLimit bounds active unary calls across all connections
// of this transporter. A non-positive limit disables admission control (default).
func WithClientConcurrencyLimit(limit int) Option {
	return func(o *options) { o.client.ConcurrencyLimit = limit }
}

// WithClientQueueTimeout limits time waiting for a concurrency slot only.
// With a non-positive timeout (default), only cancellation, the caller's
// deadline or transporter shutdown interrupts the queue.
func WithClientQueueTimeout(timeout time.Duration) Option {
	return func(o *options) { o.client.QueueTimeout = timeout }
}
