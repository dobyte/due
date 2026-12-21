// Package nacos provides a Nacos-backed implementation of service registry and discovery.
//
// It supports registering and deregistering service instances, watching the instance changes of a
// service, and querying service instances.
package nacos

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/core/net"
	"github.com/dobyte/due/v2/encoding/json"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/registry"
	"github.com/dobyte/due/v2/utils/xconv"
	"github.com/nacos-group/nacos-sdk-go/v2/clients"
	"github.com/nacos-group/nacos-sdk-go/v2/clients/naming_client"
	"github.com/nacos-group/nacos-sdk-go/v2/common/constant"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
	"golang.org/x/sync/singleflight"
)

// name is the name of the registry component.
const name = "nacos"

const (
	metaFieldID       = "id"
	metaFieldName     = "name"
	metaFieldKind     = "kind"
	metaFieldAlias    = "alias"
	metaFieldState    = "state"
	metaFieldRoutes   = "routes"
	metaFieldEvents   = "events"
	metaFieldWeight   = "weight"
	metaFieldServices = "services"
	metaFieldEndpoint = "endpoint"
	metaFieldMetadata = "metadata"
)

var _ registry.Registry = &Registry{}

// Registry is a service registry and discovery component backed by Nacos.
type Registry struct {
	opts       *options
	builtin    bool
	closed     atomic.Bool
	ops        sync.RWMutex
	initMu     sync.Mutex
	create     func() (naming_client.INamingClient, error)
	initErr    error
	retryAt    time.Time
	group      singleflight.Group
	mu         sync.Mutex
	watchers   map[string]*watcherMgr
	wg         sync.WaitGroup
	cleanupErr error
}

// NewRegistry returns a new service registry and discovery component.
func NewRegistry(opts ...Option) *Registry {
	var (
		o = defaultOptions()
		r = &Registry{opts: o, watchers: make(map[string]*watcherMgr)}
	)
	for _, opt := range opts {
		opt(o)
	}

	if o.client != nil {
		return r
	}
	serverConfigs := make([]constant.ServerConfig, 0, len(o.urls))
	for _, v := range o.urls {
		sc, err := parseServerConfig(v)
		if err != nil {
			log.Warnf("%s parse failed: %v", v, err)
			continue
		}
		serverConfigs = append(serverConfigs, sc)
	}
	if len(serverConfigs) == 0 {
		r.initErr = errors.ErrInvalidArgument
		return r
	}
	r.builtin = true
	r.create = func() (naming_client.INamingClient, error) {
		return clients.NewNamingClient(vo.NacosClientParam{
			ServerConfigs: serverConfigs,
			ClientConfig: &constant.ClientConfig{
				TimeoutMs:            uint64(o.timeout.Milliseconds()),
				BeatInterval:         int64(o.heartbeat.Milliseconds()),
				NamespaceId:          o.namespaceId,
				Endpoint:             o.endpoint,
				RegionId:             o.regionId,
				AccessKey:            o.accessKey,
				SecretKey:            o.secretKey,
				OpenKMS:              o.openKMS,
				CacheDir:             o.cacheDir,
				Username:             o.username,
				Password:             o.password,
				LogDir:               o.logDir,
				LogLevel:             o.logLevel,
				NotLoadCacheAtStart:  true,
				UpdateCacheWhenEmpty: true,
				AsyncUpdateService:   true,
				UpdateThreadNum:      20,
			},
		})
	}
	_ = r.ensureClient()
	return r
}

// ensureClient retries SDK construction at most once a second. Invalid options
// have no factory and cannot be corrected by another attempt.
func (r *Registry) ensureClient() error {
	r.initMu.Lock()
	defer r.initMu.Unlock()
	if r.closed.Load() {
		return errors.ErrRegistryClosed
	}
	if r.opts.client != nil || r.create == nil || time.Now().Before(r.retryAt) {
		return r.initErr
	}
	client, err := r.create()
	r.initErr = err
	if err != nil {
		r.retryAt = time.Now().Add(time.Second)
		return err
	}
	r.opts.client = client
	return nil
}

// Name returns the name of the service registry and discovery component.
func (r *Registry) Name() string {
	return name
}

// Register registers a service instance.
func (r *Registry) Register(ctx context.Context, ins *registry.ServiceInstance) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.ops.RLock()
	defer r.ops.RUnlock()
	if err := r.ensureClient(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	host, port, err := instanceAddress(ins)
	if err != nil {
		return err
	}

	param := vo.RegisterInstanceParam{
		Ip:          host,
		Port:        port,
		Enable:      true,
		Healthy:     true,
		Ephemeral:   true,
		ServiceName: ins.Name,
		ClusterName: r.opts.clusterName,
		GroupName:   r.opts.groupName,
		Weight:      float64(max(ins.Weight, 1)),
		Metadata:    make(map[string]string, 11),
	}

	param.Metadata[metaFieldID] = ins.ID
	param.Metadata[metaFieldName] = ins.Name
	param.Metadata[metaFieldKind] = ins.Kind
	param.Metadata[metaFieldAlias] = ins.Alias
	param.Metadata[metaFieldState] = ins.State
	param.Metadata[metaFieldEndpoint] = ins.Endpoint
	param.Metadata[metaFieldWeight] = xconv.String(int(param.Weight))

	if len(ins.Routes) > 0 {
		routes, err := marshalRoutes(ins.Routes)
		if err != nil {
			return err
		}

		param.Metadata[metaFieldRoutes] = routes
	}

	if len(ins.Events) > 0 {
		if events, err := json.Marshal(ins.Events); err != nil {
			return err
		} else {
			param.Metadata[metaFieldEvents] = xconv.BytesToString(events)
		}
	}

	if len(ins.Services) > 0 {
		if services, err := json.Marshal(ins.Services); err != nil {
			return err
		} else {
			param.Metadata[metaFieldServices] = xconv.BytesToString(services)
		}
	}

	if len(ins.Metadata) > 0 {
		if metadata, err := json.Marshal(ins.Metadata); err != nil {
			return err
		} else {
			param.Metadata[metaFieldMetadata] = xconv.BytesToString(metadata)
		}
	}

	if size := metadataSize(param.Metadata); size > nacosMetadataLimit {
		log.Warnf("instance metadata length %d exceeds the nacos limit %d, insID: %s kind: %s name: %s",
			size, nacosMetadataLimit, ins.ID, ins.Kind, ins.Name)
	}

	if ok, err := r.opts.client.RegisterInstance(param); err != nil {
		return err
	} else if !ok {
		return errors.ErrServiceRegisterFailed
	}

	return nil
}

// Deregister deregisters a service instance.
func (r *Registry) Deregister(ctx context.Context, ins *registry.ServiceInstance) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.ops.RLock()
	defer r.ops.RUnlock()
	if err := r.ensureClient(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	host, port, err := net.ParseHostPort(ins.Endpoint)
	if err != nil {
		return err
	}

	ok, err := r.opts.client.DeregisterInstance(vo.DeregisterInstanceParam{
		Ip:          host,
		Port:        port,
		ServiceName: ins.Name,
		Cluster:     r.opts.clusterName,
		GroupName:   r.opts.groupName,
		Ephemeral:   true,
	})
	if err != nil {
		return err
	}

	if !ok {
		return errors.ErrServiceDeregisterFailed
	}

	return nil
}

// Watch shares one worker per service. A canceled waiter releases its own
// reference without interrupting the other callers waiting for initialization.
func (r *Registry) Watch(ctx context.Context, serviceName string) (registry.Watcher, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r.mu.Lock()
		if r.closed.Load() {
			r.mu.Unlock()
			return nil, errors.ErrRegistryClosed
		}
		m := r.watchers[serviceName]
		if m == nil {
			m = newWatcherMgr(r, serviceName, nil)
			r.watchers[serviceName] = m
			r.wg.Go(m.run)
		}
		if m.stopping {
			r.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-m.done:
				continue
			}
		}
		w := &watcher{wm: m, changed: make(chan struct{}, 1), stopped: make(chan struct{})}
		m.watchers[w] = struct{}{}
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			w.detach()
			return nil, ctx.Err()
		case <-m.stop:
			return nil, errors.ErrRegistryClosed
		case <-m.ready:
			if m.initErr != nil {
				w.detach()
				return nil, m.initErr
			}
			if err := ctx.Err(); err != nil {
				w.detach()
				return nil, err
			}
			if r.closed.Load() {
				w.detach()
				return nil, errors.ErrRegistryClosed
			}
			w.signal()
			return w, nil
		}
	}
}

// Services returns the current snapshot. SDK calls have no context parameter,
// so share an in-flight query and let each caller bound its own wait.
func (r *Registry) Services(ctx context.Context, serviceName string) ([]*registry.ServiceInstance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.closed.Load() {
		r.mu.Unlock()
		return nil, errors.ErrRegistryClosed
	}
	m := r.watchers[serviceName]
	if m != nil && !m.stopping {
		select {
		case <-m.ready:
			if m.initErr == nil {
				snapshot := m.serviceInstances
				r.mu.Unlock()
				return cloneServices(snapshot), nil
			}
		default:
		}
	}
	r.mu.Unlock()
	ch := r.group.DoChan(serviceName, func() (any, error) {
		r.ops.RLock()
		defer r.ops.RUnlock()
		if err := r.ensureClient(); err != nil {
			return nil, err
		}
		return r.selectServices(serviceName)
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if res.Err != nil {
			return nil, res.Err
		}
		return cloneServices(res.Val.([]*registry.ServiceInstance)), nil
	}
}

// Close drains the subscription workers and SDK calls before closing the client.
func (r *Registry) Close() error {
	r.mu.Lock()
	if !r.closed.Swap(true) {
		for _, m := range r.watchers {
			m.shutdown()
		}
	}
	r.mu.Unlock()
	r.wg.Wait()
	r.ops.Lock()
	defer r.ops.Unlock()
	if r.builtin && r.opts.client != nil {
		r.opts.client.CloseClient()
		r.opts.client = nil
	}
	return r.cleanupErr
}

func (r *Registry) selectServices(serviceName string) ([]*registry.ServiceInstance, error) {
	instances, err := r.opts.client.SelectInstances(vo.SelectInstancesParam{
		ServiceName: serviceName,
		Clusters:    []string{r.opts.clusterName},
		GroupName:   r.opts.groupName,
		HealthyOnly: true,
	})
	// v2.3.6 reports an empty service as a non-nil empty slice plus this error.
	if err != nil && !(instances != nil && len(instances) == 0 && err.Error() == "instance list is empty!") {
		return nil, err
	}
	return parseInstances(serviceName, instances)
}
