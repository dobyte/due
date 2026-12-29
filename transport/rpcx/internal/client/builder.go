package client

import (
	"context"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/transport/rpcx/v2/internal/resolver"
	"github.com/dobyte/due/transport/rpcx/v2/internal/resolver/direct"
	"github.com/dobyte/due/transport/rpcx/v2/internal/resolver/discovery"
	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/def"
	"github.com/dobyte/due/v2/core/tls"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/registry"
	cli "github.com/smallnest/rpcx/client"
	proto "github.com/smallnest/rpcx/protocol"
	"golang.org/x/sync/singleflight"
)

const defaultPoolSize = 10

const maxConcurrentEncoders = 64

const defaultTimeout = 10 * time.Second

// Builder is the client connection pool builder that creates rpcx connection pools and manages
// their lifecycle.
type Builder struct {
	ctx       context.Context
	cancel    context.CancelFunc
	opts      *Options
	dialOpts  cli.Option
	builders  map[string]resolver.Builder
	sfg       singleflight.Group
	pools     sync.Map
	peers     sync.Map // peerKey -> *peer, shared by calls on the same pool member
	dials     sync.Map // peerKey -> *dialRound, shared until ClientConnected returns
	watcher   registry.Watcher
	watchDone chan struct{}
	poolMu    sync.RWMutex // OneClientPool.Close clears the slice read by Get.
	encoders  chan struct{}
	poolRefs  atomic.Int64 // One builder reference plus one for each admitted Call.
	closed    bool
}

// Options holds the client options.
type Options struct {
	PoolSize   int
	CAFile     string
	ServerName string
	Dispatch   cluster.Dispatch
	Discovery  registry.Discovery
	FailMode   cli.FailMode
}

// NewBuilder prepares the resolvers and TLS configuration. The caller must run InitDiscovery
// before publishing the builder and close it even if InitDiscovery fails.
func NewBuilder(ctx context.Context, opts *Options) (*Builder, error) {
	b := &Builder{encoders: make(chan struct{}, maxConcurrentEncoders)}
	b.opts = opts
	b.builders = make(map[string]resolver.Builder)
	b.dialOpts = cli.DefaultOption
	b.dialOpts.CompressType = proto.Gzip
	b.RegisterBuilder(direct.NewBuilder())
	if opts.Discovery != nil {
		b.RegisterBuilder(discovery.NewBuilder())
	}

	if opts.CAFile != "" && opts.ServerName != "" {
		cfg, err := tls.MakeTCPClientTLSConfig(opts.CAFile, opts.ServerName)
		if err != nil {
			return nil, err
		}
		b.dialOpts.TLSConfig = cfg
	} else if opts.CAFile != "" || opts.ServerName != "" {
		log.Warn("rpcx client use insecure credentials")
	}

	b.ctx, b.cancel = context.WithCancel(ctx)
	b.poolRefs.Store(1)
	return b, nil
}

// RegisterBuilder registers a resolver builder.
func (b *Builder) RegisterBuilder(builder resolver.Builder) {
	b.builders[builder.Scheme()] = builder
}

// InitDiscovery subscribes before loading instances. Close owns the subscription from the
// moment Watch succeeds, including on cancellation or a failed initial query.
func (b *Builder) InitDiscovery() error {
	if b.opts.Discovery == nil {
		return nil
	}

	ctx, cancel := context.WithTimeout(b.ctx, defaultTimeout)
	watcher, err := b.opts.Discovery.Watch(ctx, cluster.Mesh.String())
	cancel()
	if err != nil {
		return err
	}
	b.watcher = watcher
	if err := b.ctx.Err(); err != nil {
		return err
	}

	ctx, cancel = context.WithTimeout(b.ctx, defaultTimeout)
	instances, err := b.opts.Discovery.Services(ctx, cluster.Mesh.String())
	cancel()
	if err != nil {
		return err
	}

	b.updateInstances(instances)

	b.watchDone = make(chan struct{})
	go b.watch()

	return nil
}

// watch watches service instance changes and synchronizes them to the resolver builders.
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
				// The watcher has stopped; exit the loop to avoid spinning.
				return
			}
			// For other errors, back off briefly and retry to avoid a busy loop.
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

// updateInstances updates the service instance state and dispatches it to the resolver builders.
func (b *Builder) updateInstances(instances []*registry.ServiceInstance) {
	for _, builder := range b.builders {
		builder.UpdateStates(instances)
	}
	b.prunePeers()
}

func (b *Builder) client(pool *cli.OneClientPool) *Client {
	return &Client{cli: pool.Get(), builder: b, discovery: pool.GetPlugins().(*routingPlugins).discovery}
}

// Build builds a client.
//
// A connection pool for the same target is cached and reused, and singleflight prevents concurrent
// duplicate pool creation.
func (b *Builder) Build(target string) (*Client, error) {
	b.poolMu.RLock()
	if b.closed || b.ctx.Err() != nil {
		b.poolMu.RUnlock()
		return nil, errors.ErrClientClosed
	}

	if val, ok := b.pools.Load(target); ok {
		c := b.client(val.(*cli.OneClientPool))
		b.poolMu.RUnlock()
		return c, nil
	}

	defer b.poolMu.RUnlock()
	val, err, _ := b.sfg.Do(target, func() (any, error) {
		if pool, ok := b.pools.Load(target); ok {
			return pool, nil
		}
		u, err := url.Parse(target)
		if err != nil {
			return nil, err
		}

		builder, ok := b.builders[u.Scheme]
		if !ok {
			return nil, errors.ErrMissingResolver
		}

		dis, err := builder.Build(u)
		if err != nil {
			return nil, err
		}

		var (
			pool       *cli.OneClientPool
			plugins    *routingPlugins
			selectMode cli.SelectMode
			discovery  = &poolDiscovery{ServiceDiscovery: dis, done: b.ctx.Done()}
			poolOpts   = b.dialOpts
			size       = b.opts.PoolSize
		)
		if size <= 0 {
			size = defaultPoolSize
		}

		switch b.opts.Dispatch {
		case def.Random:
			selectMode = cli.RandomSelect
		case def.WeightedRoundRobin:
			selectMode = cli.WeightedRoundRobin
		default:
			// ConsistentHash overrides this selector in the pool plugin.
			selectMode = cli.RoundRobin
		}

		// A sticky native connection bypasses DoWrapSelect entirely. Due
		// implements Failtry affinity per invocation instead.
		poolOpts.Sticky = false
		pool = cli.NewOneClientPool(size, b.opts.FailMode, selectMode, discovery, poolOpts)
		plugins = &routingPlugins{PluginContainer: cli.NewPluginContainer(), managed: true}
		if _, fixed := dis.(*cli.Peer2PeerDiscovery); !fixed {
			plugins.discovery = discovery
		}
		if b.opts.Dispatch == def.ConsistentHash {
			plugins.Add(hashSelector{discovery: discovery, done: b.ctx.Done()})
		}
		pool.SetPlugins(plugins)
		b.pools.Store(target, pool)
		return pool, nil
	})
	if err != nil {
		return nil, err
	}

	return b.client(val.(*cli.OneClientPool)), nil
}

// Close closes the builder and releases all connection pools and watch resources. It is idempotent.
func (b *Builder) Close() error {
	// Wait for all pool creation and Get calls before releasing any pool.
	b.poolMu.Lock()
	if b.closed {
		b.poolMu.Unlock()
		return nil
	}
	b.closed = true
	b.poolMu.Unlock()

	var firstErr error

	b.cancel()
	// A failed Stop may leave Next blocked. Never hold up connection cleanup on it.
	if b.watcher != nil {
		if firstErr = b.watcher.Stop(); firstErr == nil && b.watchDone != nil {
			select {
			case <-b.watchDone:
			case <-time.After(time.Second):
				firstErr = context.DeadlineExceeded
			}
		}
	}

	// Never wait on a call that may itself have invoked Close from a plugin.
	// RPCX requires the pool to be idle before it is closed.
	b.releasePools()

	// Close the resolver builders and release the watch resources.
	for _, builder := range b.builders {
		if err := builder.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}

	return firstErr
}

func (b *Builder) releasePools() {
	if b.poolRefs.Add(-1) != 0 {
		return
	}
	b.peers.Range(func(_, value any) bool {
		value.(*peer).retire()
		return true
	})
	b.peers.Clear()
	b.pools.Range(func(_, value any) bool {
		value.(*cli.OneClientPool).Close()
		return true
	})
	b.pools.Clear()
}
