package client

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/dobyte/due/transport/grpc/v2/internal/balancer/ch"
	_ "github.com/dobyte/due/transport/grpc/v2/internal/balancer/random"
	_ "github.com/dobyte/due/transport/grpc/v2/internal/balancer/roundrobin"
	_ "github.com/dobyte/due/transport/grpc/v2/internal/balancer/wrr"
	iresolver "github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"github.com/dobyte/due/transport/grpc/v2/internal/resolver/direct"
	"github.com/dobyte/due/transport/grpc/v2/internal/resolver/discovery"
	"github.com/dobyte/due/v2/core/def"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/registry"
	"github.com/dobyte/due/v2/utils/xreflect"
	"golang.org/x/sync/singleflight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/resolver"
)

const (
	defaultTimeout         = 10 * time.Second
	sweepInterval          = time.Minute
	connectionCloseTimeout = 250 * time.Millisecond
)

// Options holds the client options.
type Options struct {
	CAFile            string
	ServerName        string
	Dispatch          def.Dispatch
	Discovery         registry.Discovery
	DialOpts          []grpc.DialOption
	EmptySnapshotWait time.Duration
	ConcurrencyLimit  int
	QueueTimeout      time.Duration
}

// Builder is the client connection builder that creates gRPC connections and manages their
// lifecycle.
type Builder struct {
	ctx            context.Context
	cancel         context.CancelFunc
	nativeOpts     []grpc.DialOption
	nativeSchemes  *sync.Map // Due scheme -> lazy resolver selection when dial options are present
	dialOpts       []grpc.DialOption
	discoveryOpts  []grpc.DialOption
	discoveryReady atomic.Bool
	resolvers      []resolver.Builder
	routes         iresolver.Snapshot
	sfg            singleflight.Group
	connections    sync.Map
	sweepDone      chan struct{}
	closed         atomic.Bool

	emptyWait     time.Duration
	emptySnapshot atomic.Bool
	limiter       *unaryLimiter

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
	b.emptyWait = opts.EmptySnapshotWait
	if opts.ConcurrencyLimit > 0 {
		b.limiter = &unaryLimiter{
			lifetime: b.ctx,
			slots:    make(chan struct{}, opts.ConcurrencyLimit),
			timeout:  opts.QueueTimeout,
		}
	}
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
		b.dialOpts = append(b.dialOpts, grpc.WithDefaultServiceConfig(`{"loadBalancingConfig": [{"due_round_robin":{}}]}`))
	}

	// grpc-go selects the first local builder with the requested scheme.
	b.dialOpts = append(b.dialOpts, opts.DialOpts...)
	b.nativeOpts = b.dialOpts
	if len(opts.DialOpts) != 0 {
		b.nativeSchemes = &sync.Map{}
	}
	b.discoveryOpts = append([]grpc.DialOption(nil), b.dialOpts...)
	b.discoveryOpts = append(b.discoveryOpts, grpc.WithResolvers(b.resolvers...))
	b.dialOpts = append(b.dialOpts, grpc.WithResolvers(b.resolvers[0]))

	b.sweepDone = make(chan struct{})
	go b.sweep()
	return b, nil
}

// A target may never be requested again after a rollout. Drop only terminal
// channels. An idle or disconnected channel can still have active owners.
func (b *Builder) sweep() {
	defer close(b.sweepDone)
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			b.connections.Range(func(key, value any) bool {
				if value.(*grpc.ClientConn).GetState() == connectivity.Shutdown {
					b.connections.CompareAndDelete(key, value)
				}
				return true
			})
		}
	}
}

// DiscoveryReady reports whether the initial snapshot was installed.
func (b *Builder) DiscoveryReady() bool { return b.discoveryReady.Load() }

// StartDiscovery returns an unattached watcher to the caller for cleanup on
// failure. Close can run concurrently with both registry calls.
func (b *Builder) StartDiscovery(d registry.Discovery) (registry.Watcher, error) {
	if xreflect.IsNil(d) {
		return nil, nil
	}
	w, snapshot, err := b.subscribe(d)
	if err != nil {
		return w, err
	}

	if b.ctx.Err() != nil {
		return w, errors.ErrClientClosed
	}
	b.updateInstances(snapshot.instances)
	b.watchMu.Lock()
	defer b.watchMu.Unlock()
	if b.ctx.Err() != nil || b.closed.Load() {
		return w, errors.ErrClientClosed
	}
	b.watcher = w
	b.watchDone = make(chan struct{})
	b.discoveryReady.Store(true)
	go b.watch(d, w, snapshot)
	return nil, nil
}

func (b *Builder) watch(d registry.Discovery, w registry.Watcher, snapshot *watchSnapshot) {
	defer close(b.watchDone)
	delay := time.Second
	for b.ctx.Err() == nil {
		instances, err := snapshot.next(b, d, w)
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
			if err := StopWatcher(old); err != nil {
				log.Warnf("stop retired grpc watcher failed: %v", err)
			}
		}
		for {
			if !b.wait(delay) {
				return
			}
			delay = min(2*delay, 30*time.Second)
			w, snapshot, err = b.subscribe(d)
			if err != nil {
				if w != nil {
					if stopErr := StopWatcher(w); stopErr != nil {
						log.Warnf("stop grpc watcher after failed query: %v", stopErr)
					}
				}
				continue
			}
			b.watchMu.Lock()
			if b.ctx.Err() != nil {
				b.watchMu.Unlock()
				_ = StopWatcher(w)
				return
			}
			b.watcher = w
			b.watchMu.Unlock()
			b.updateInstances(snapshot.instances)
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
	if b.emptyWait > 0 {
		b.emptySnapshot.Store(len(instances) == 0)
	}
	parsed, changes := b.routes.Update(instances)
	for _, r := range b.resolvers {
		r.(iresolver.Builder).UpdateParsed(parsed, changes)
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
	if b.closed.Load() || b.ctx.Err() != nil {
		return nil, errors.ErrClientClosed
	}

	if c := b.cached(target); c != nil {
		return c, nil
	}
	if key := b.cacheTarget(target); key != target {
		if c := b.cached(key); c != nil {
			return c, nil
		}
		// A lookup may borrow a prefix. Do not retain the caller's query
		// in either the connection cache or grpc.ClientConn.
		if strings.HasPrefix(target, key) {
			key = strings.Clone(key)
		}
		target = key
	}
	c, err, _ := b.sfg.Do(target, func() (any, error) {
		if b.closed.Load() || b.ctx.Err() != nil {
			return nil, errors.ErrClientClosed
		}
		// A previous flight may have finished since the first cache lookup.
		if c := b.cached(target); c != nil {
			return c, nil
		}

		opts := b.dialOpts
		ready := b.discoveryReady.Load()
		if ready {
			opts = b.discoveryOpts
		}
		// Invalid Due syntax may still belong to an explicit native resolver.
		// Omit our local builder and reject implicit DNS fallback.
		scheme, valid := targetScheme(target)
		if !valid {
			opts = b.nativeOpts
		}
		if b.emptyWait > 0 && valid && (scheme == "discovery" && ready || InstanceTarget(target)) {
			r := &recoveryResolver{Builder: b.resolvers[0], empty: &b.emptySnapshot, wait: b.emptyWait}
			if scheme == "discovery" {
				r.Builder = b.resolvers[1]
			}
			// User resolvers stay first. Only the selected builder sees updates.
			opts = append(slices.Clip(b.nativeOpts), grpc.WithResolvers(r), grpc.WithChainUnaryInterceptor(r.intercept))
		}
		if b.limiter != nil {
			opts = append(slices.Clip(opts), grpc.WithChainUnaryInterceptor(b.limiter.intercept))
		}
		cc, err := grpc.NewClient(target, opts...)
		if err != nil {
			return nil, err
		}

		// Preserve explicitly supplied native resolvers, but reject gRPC's
		// implicit DNS fallback for an unconfigured discovery target.
		if (scheme == "direct" || !valid) && !strings.HasPrefix(cc.CanonicalTarget(), scheme+":") {
			_ = cc.Close()
			return nil, errors.ErrInvalidArgument
		}
		if scheme == "discovery" && !strings.HasPrefix(cc.CanonicalTarget(), "discovery:") {
			_ = cc.Close()
			return nil, errors.ErrMissingDiscovery
		}
		b.connections.Store(target, cc)

		// Prevent storing an already-closed connection when Close and Build run concurrently.
		if b.closed.Load() || b.ctx.Err() != nil {
			_ = cc.Close()
			b.connections.CompareAndDelete(target, cc)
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
	return b.CloseAndNotify(nil)
}

// CloseAndNotify releases concurrent callers once channels reach Shutdown
// or the shared close deadline expires. Only the initiator joins callbacks.
func (b *Builder) CloseAndNotify(shutdown chan<- struct{}) error {
	if !b.closed.CompareAndSwap(false, true) {
		if shutdown != nil {
			close(shutdown)
		}
		return nil
	}

	// Notify the watch goroutine to exit.
	if b.cancel != nil {
		b.cancel()
	}

	if b.sweepDone != nil {
		<-b.sweepDone
	}

	// A third-party watcher can block even in Stop. Start it independently
	// so both connection shutdown and reentrant Close can make progress.
	b.watchMu.Lock()
	done := b.watchDone
	b.watchMu.Unlock()
	if done == nil {
		return b.closeConnections(shutdown)
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	var stopped chan error
	if w := b.takeWatcher(); w != nil {
		stopped = make(chan error, 1)
		go func() { stopped <- StopWatcher(w) }()
	}
	connErr := b.closeConnections(shutdown)
	if stopped != nil {
		select {
		case err := <-stopped:
			if err != nil {
				return err
			}
		case <-timer.C:
			return context.DeadlineExceeded
		}
	}
	select {
	case <-done:
		return connErr
	case <-timer.C:
		return context.DeadlineExceeded
	}
}

// A resolver can initiate Close while gRPC holds its idle transition lock.
// Start every close independently and bound both waits with one deadline.
// A late native close can still finish after its callback is released.
func (b *Builder) closeConnections(shutdown chan<- struct{}) error {
	var (
		conns    []*grpc.ClientConn
		firstErr error
		finished chan error
	)
	b.connections.Range(func(key, value any) bool {
		conns = append(conns, value.(*grpc.ClientConn))
		b.connections.CompareAndDelete(key, value)
		return true
	})
	if len(conns) == 0 {
		if shutdown != nil {
			close(shutdown)
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectionCloseTimeout)
	defer cancel()
	finished = make(chan error, len(conns))
	for _, cc := range conns {
		go func() { finished <- cc.Close() }()
	}
	// Active closes enter Shutdown before joining native callbacks. Release
	// reentrant Close calls before waiting for those callbacks to return.
	for _, cc := range conns {
		for state := cc.GetState(); state != connectivity.Shutdown; state = cc.GetState() {
			if !cc.WaitForStateChange(ctx, state) {
				break
			}
		}
	}
	if shutdown != nil {
		close(shutdown)
	}
	for range conns {
		select {
		case err := <-finished:
			if err != nil && !errors.Is(err, grpc.ErrClientConnClosing) && firstErr == nil {
				firstErr = err
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return firstErr
}
