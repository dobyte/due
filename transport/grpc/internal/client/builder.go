package client

import (
	"context"
	"strings"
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
	"google.golang.org/grpc/connectivity"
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
	ctx            context.Context
	cancel         context.CancelFunc
	dialOpts       []grpc.DialOption
	discoveryOpts  []grpc.DialOption
	discoveryReady atomic.Bool
	resolvers      []resolver.Builder
	sfg            singleflight.Group
	connections    sync.Map
	closed         atomic.Bool

	watchMu   sync.Mutex
	watcher   registry.Watcher
	watchDone chan struct{}
}

// NewBuilder returns a new client connection builder.
//
// It initializes the transport credentials, resolvers and load balancing strategy according to the
// options.
func NewBuilder(ctx context.Context, opts *Options) (*Builder, error) {
	var (
		err  error
		cred credentials.TransportCredentials
		b    = &Builder{}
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

	b.ctx, b.cancel = context.WithCancel(ctx)
	b.resolvers = []resolver.Builder{direct.NewBuilder(), discovery.NewBuilder()}
	b.dialOpts = make([]grpc.DialOption, 0, len(opts.DialOpts)+3)
	b.dialOpts = append(b.dialOpts, grpc.WithTransportCredentials(cred))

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

	// Both option sets are immutable. User resolvers retain precedence.
	b.discoveryOpts = append([]grpc.DialOption(nil), b.dialOpts...)
	b.discoveryOpts = append(b.discoveryOpts, grpc.WithResolvers(b.resolvers...))
	b.discoveryOpts = append(b.discoveryOpts, opts.DialOpts...)
	b.dialOpts = append(b.dialOpts, grpc.WithResolvers(b.resolvers[0]))
	b.dialOpts = append(b.dialOpts, opts.DialOpts...)

	if err := b.StartDiscovery(opts.Discovery); err != nil {
		b.cancel()
		return nil, err
	}

	return b, nil
}

// StartDiscovery is serialized with initialization and Close by the transporter.
// On failure the same builder can be retried without dropping direct connections.
func (b *Builder) StartDiscovery(d registry.Discovery) error {
	if d == nil {
		return nil
	}
	w, instances, err := b.subscribe(d)
	if err != nil {
		return err
	}

	b.watcher = w
	b.watchDone = make(chan struct{})
	b.updateInstances(instances)
	b.discoveryReady.Store(true)
	go b.watch(d, w)
	return nil
}

func (b *Builder) subscribe(d registry.Discovery) (registry.Watcher, []*registry.ServiceInstance, error) {
	ctx, cancel := context.WithTimeout(b.ctx, defaultTimeout)
	instances, err := d.Services(ctx, cluster.Mesh.String())
	cancel()
	if err != nil {
		return nil, nil, err
	}
	if err := b.ctx.Err(); err != nil {
		return nil, nil, err
	}

	ctx, cancel = context.WithTimeout(b.ctx, defaultTimeout)
	w, err := d.Watch(ctx, cluster.Mesh.String())
	cancel()
	if err != nil {
		return nil, nil, err
	}
	if w == nil {
		return nil, nil, errors.ErrWatcherStopped
	}
	return w, instances, nil
}

func (b *Builder) watch(d registry.Discovery, w registry.Watcher) {
	defer close(b.watchDone)
	delay := time.Second
	for b.ctx.Err() == nil {
		instances, err := w.Next()
		if b.ctx.Err() != nil {
			return
		}
		if err == nil {
			delay = time.Second
			b.updateInstances(instances)
			continue
		}
		if !errors.Is(err, errors.ErrWatcherStopped) {
			if !b.wait(time.Second) {
				return
			}
			continue
		}

		// Take ownership before stopping outside the lock. Close may have
		// already taken the watcher to unblock Next.
		if old := b.takeWatcher(); old != nil {
			if err := old.Stop(); err != nil {
				log.Warnf("stop retired grpc watcher failed: %v", err)
			}
		}
		for {
			if !b.wait(delay) {
				return
			}
			delay = min(2*delay, 30*time.Second)
			w, instances, err = b.subscribe(d)
			if err != nil {
				continue
			}
			b.watchMu.Lock()
			if b.ctx.Err() != nil {
				b.watchMu.Unlock()
				_ = w.Stop()
				return
			}
			b.watcher = w
			b.watchMu.Unlock()
			b.updateInstances(instances)
			break
		}
	}
}

func (b *Builder) wait(delay time.Duration) bool {
	select {
	case <-b.ctx.Done():
		return false
	case <-time.After(delay):
		return b.ctx.Err() == nil
	}
}

func (b *Builder) takeWatcher() registry.Watcher {
	b.watchMu.Lock()
	w := b.watcher
	b.watcher = nil
	b.watchMu.Unlock()
	return w
}

// updateInstances updates the service instances.
func (b *Builder) updateInstances(instances []*registry.ServiceInstance) {
	for _, r := range b.resolvers {
		r.(iresolver.Builder).UpdateStates(instances)
	}
}

// Only Shutdown is terminal. gRPC reconnects transiently failed channels itself.
func (b *Builder) cached(target string) *grpc.ClientConn {
	v, ok := b.connections.Load(target)
	if !ok {
		return nil
	}
	cc := v.(*grpc.ClientConn)
	if cc.GetState() == connectivity.Shutdown {
		b.connections.CompareAndDelete(target, cc)
		return nil
	}
	return cc
}

// Build builds a connection.
//
// A connection for the same target is cached and reused, and singleflight prevents concurrent
// duplicate connection attempts.
func (b *Builder) Build(target string) (*grpc.ClientConn, error) {
	if b.closed.Load() {
		return nil, errors.ErrClientClosed
	}

	if c := b.cached(target); c != nil {
		return c, nil
	}

	c, err, _ := b.sfg.Do(target, func() (any, error) {
		if b.closed.Load() {
			return nil, errors.ErrClientClosed
		}
		// A previous flight may have finished since the first cache lookup.
		if c := b.cached(target); c != nil {
			return c, nil
		}

		opts := b.dialOpts
		if b.discoveryReady.Load() {
			opts = b.discoveryOpts
		}
		cc, err := grpc.NewClient(target, opts...)
		if err != nil {
			return nil, err
		}

		// Preserve explicitly supplied native resolvers, but reject gRPC's
		// implicit DNS fallback for an unconfigured discovery target.
		if strings.HasPrefix(target, "discovery://") && !strings.HasPrefix(cc.CanonicalTarget(), "discovery:") {
			_ = cc.Close()
			return nil, errors.ErrMissingDiscovery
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
	if b.watchDone != nil {
		if w := b.takeWatcher(); w != nil {
			firstErr = w.Stop()
		}
		if firstErr == nil {
			select {
			case <-b.watchDone:
			case <-time.After(time.Second):
				firstErr = context.DeadlineExceeded
			}
		}
	}

	// Close all connections and clear the cache.
	b.connections.Range(func(key, value any) bool {
		if err := value.(*grpc.ClientConn).Close(); err != nil && !errors.Is(err, grpc.ErrClientConnClosing) && firstErr == nil {
			firstErr = err
		}
		b.connections.Delete(key)
		return true
	})

	return firstErr
}
