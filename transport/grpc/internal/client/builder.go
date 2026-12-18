package client

import (
	"context"
	"sync"
	"time"

	_ "github.com/dobyte/due/transport/grpc/v2/internal/balancer/ch"
	_ "github.com/dobyte/due/transport/grpc/v2/internal/balancer/random"
	_ "github.com/dobyte/due/transport/grpc/v2/internal/balancer/wrr"
	iresolver "github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"github.com/dobyte/due/transport/grpc/v2/internal/resolver/direct"
	"github.com/dobyte/due/transport/grpc/v2/internal/resolver/discovery"
	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/def"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/registry"
	"go.uber.org/atomic"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/resolver"
)

const defaultTimeout = 10 * time.Second

// Options holds the client options.
type Options struct {
	CAFile     string
	ServerName string
	Dispatch   def.Dispatch
	Discovery  registry.Discovery
	DialOpts   []grpc.DialOption
}

// Builder is the client connection builder that creates gRPC connections and manages their
// lifecycle.
type Builder struct {
	ctx         context.Context
	cancel      context.CancelFunc
	opts        *Options
	dialOpts    []grpc.DialOption
	resolvers   []resolver.Builder
	sfg         singleflight.Group
	connections sync.Map
	watcher     registry.Watcher
	watchDone   chan struct{}
	closed      atomic.Bool
}

// NewBuilder returns a new client connection builder.
//
// It initializes the transport credentials, resolvers and load balancing strategy according to the
// options.
func NewBuilder(ctx context.Context, opts *Options) (*Builder, error) {
	var (
		err       error
		cred      credentials.TransportCredentials
		resolvers = make([]resolver.Builder, 0, 2)
		b         = &Builder{opts: opts}
	)

	if opts.CAFile != "" && opts.ServerName != "" {
		if cred, err = credentials.NewClientTLSFromFile(opts.CAFile, opts.ServerName); err != nil {
			return nil, err
		}
	} else {
		if opts.CAFile != "" || opts.ServerName != "" {
			log.Warn("grpc client use insecure credentials")
		}

		cred = insecure.NewCredentials()
	}

	resolvers = append(resolvers, direct.NewBuilder())

	if opts.Discovery != nil {
		resolvers = append(resolvers, discovery.NewBuilder())
	}

	b.ctx, b.cancel = context.WithCancel(ctx)
	b.resolvers = resolvers
	b.dialOpts = make([]grpc.DialOption, 0, len(opts.DialOpts)+2)
	b.dialOpts = append(b.dialOpts, grpc.WithTransportCredentials(cred))
	b.dialOpts = append(b.dialOpts, grpc.WithResolvers(resolvers...))

	switch opts.Dispatch {
	case def.Random:
		b.dialOpts = append(b.dialOpts, grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [{"random":{}}]}`))
	case def.WeightedRoundRobin:
		b.dialOpts = append(b.dialOpts, grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [{"wrr":{}}]}`))
	case def.ConsistentHash:
		b.dialOpts = append(b.dialOpts, grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [{"ch":{}}]}`))
	default:
		b.dialOpts = append(b.dialOpts, grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [{"round_robin":{}}]}`))
	}

	b.dialOpts = append(b.dialOpts, opts.DialOpts...)

	if err := b.init(); err != nil {
		b.cancel()
		return nil, err
	}

	return b, nil
}

// init initializes service discovery by loading the initial instances and starting the instance
// change watcher.
func (b *Builder) init() error {
	if b.opts.Discovery == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(b.ctx, defaultTimeout)
	instances, err := b.opts.Discovery.Services(ctx, cluster.Mesh.String())
	cancel()
	if err != nil {
		return err
	}
	if err := b.ctx.Err(); err != nil {
		return err
	}

	ctx, cancel = context.WithTimeout(b.ctx, defaultTimeout)
	watcher, err := b.opts.Discovery.Watch(ctx, cluster.Mesh.String())
	cancel()
	if err != nil {
		return err
	}

	b.watcher = watcher
	b.updateInstances(instances)

	b.watchDone = make(chan struct{})
	go b.watch()

	return nil
}

func (b *Builder) watch() {
	defer close(b.watchDone)
	for {
		select {
		case <-b.ctx.Done():
			return
		default:
		}

		instances, err := b.watcher.Next()
		if b.ctx.Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, errors.ErrWatcherStopped) {
				return
			}
			select {
			case <-b.ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}

		b.updateInstances(instances)
	}
}

// updateInstances updates the service instances.
func (b *Builder) updateInstances(instances []*registry.ServiceInstance) {
	for _, r := range b.resolvers {
		r.(iresolver.Builder).UpdateStates(instances)
	}
}

// Build builds a connection.
//
// A connection for the same target is cached and reused, and singleflight prevents concurrent
// duplicate connection attempts.
func (b *Builder) Build(target string) (*grpc.ClientConn, error) {
	if b.closed.Load() {
		return nil, errors.ErrClientClosed
	}

	if c, ok := b.connections.Load(target); ok {
		return c.(*grpc.ClientConn), nil
	}

	c, err, _ := b.sfg.Do(target, func() (any, error) {
		if b.closed.Load() {
			return nil, errors.ErrClientClosed
		}
		// A previous flight may have finished since the first cache lookup.
		if c, ok := b.connections.Load(target); ok {
			return c, nil
		}

		cc, err := grpc.NewClient(target, b.dialOpts...)
		if err != nil {
			return nil, err
		}

		b.connections.Store(target, cc)

		// Prevent storing an already-closed connection when Close and Build run concurrently.
		if b.closed.Load() {
			_ = cc.Close()
			b.connections.Delete(target)
			return nil, errors.ErrClientClosed
		}

		return cc, nil
	})
	if err != nil {
		return nil, err
	}

	return c.(*grpc.ClientConn), nil
}

// Close closes the builder and releases all connections and resources. It is idempotent.
func (b *Builder) Close() error {
	if !b.closed.CompareAndSwap(false, true) {
		return nil
	}

	// Notify the watch goroutine to exit.
	if b.cancel != nil {
		b.cancel()
	}

	var firstErr error
	// A failed Stop may leave Next blocked. Never hold up connection cleanup on it.
	if b.watcher != nil {
		if firstErr = b.watcher.Stop(); firstErr == nil {
			select {
			case <-b.watchDone:
			case <-time.After(time.Second):
				firstErr = context.DeadlineExceeded
			}
		}
	}

	// Close all connections and clear the cache.
	b.connections.Range(func(key, value any) bool {
		if err := value.(*grpc.ClientConn).Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		b.connections.Delete(key)
		return true
	})

	return firstErr
}
