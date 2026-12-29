package nacos

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/registry"
	"github.com/nacos-group/nacos-sdk-go/v2/model"
	"github.com/nacos-group/nacos-sdk-go/v2/vo"
)

// Only a wake-up is shared. Each reader takes its own copy of the latest snapshot.
type watcher struct {
	wm      *watcherMgr
	changed chan struct{}
	stopped chan struct{}
}

func (w *watcher) signal() {
	select {
	case w.changed <- struct{}{}:
	default:
	}
}

func (w *watcher) Next() ([]*registry.ServiceInstance, error) {
	select {
	case <-w.stopped:
		return nil, errors.ErrWatcherStopped
	case <-w.changed:
	}
	select {
	case <-w.stopped:
		return nil, errors.ErrWatcherStopped
	default:
		return w.wm.services()
	}
}

func (w *watcher) detach() bool {
	m := w.wm
	m.registry.mu.Lock()
	defer m.registry.mu.Unlock()
	if _, ok := m.watchers[w]; !ok {
		return false
	}
	delete(m.watchers, w)
	close(w.stopped)
	if len(m.watchers) > 0 {
		return false
	}
	m.shutdown()
	return true
}

func (w *watcher) Stop() error {
	if !w.detach() {
		return nil
	}
	// Unsubscribe may block for the full SDK timeout. The worker remains owned
	// by the registry and Close waits for it even if Stop times out.
	select {
	case <-w.wm.done:
		return w.wm.cleanupErr
	case <-time.After(100 * time.Millisecond):
		return context.DeadlineExceeded
	}
}

// Registry.mu protects membership, lifecycle and snapshot publication. Never
// call the SDK under this lock: Subscribe can synchronously invoke callback.
type watcherMgr struct {
	registry         *Registry
	serviceName      string
	watchers         map[*watcher]struct{}
	stopping         bool
	ready            chan struct{}
	stop             chan struct{}
	done             chan struct{}
	initErr          error
	cleanupErr       error
	callbackID       uint64
	revision         uint64
	serviceInstances []*registry.ServiceInstance
}

func newWatcherMgr(r *Registry, name string, services []*registry.ServiceInstance) *watcherMgr {
	return &watcherMgr{
		registry:         r,
		serviceName:      name,
		serviceInstances: services,
		watchers:         make(map[*watcher]struct{}),
		ready:            make(chan struct{}),
		stop:             make(chan struct{}),
		done:             make(chan struct{}),
	}
}

// shutdown requires Registry.mu.
func (m *watcherMgr) shutdown() {
	if m.stopping {
		return
	}
	m.stopping = true
	close(m.stop)
	for w := range m.watchers {
		close(w.stopped)
		delete(m.watchers, w)
	}
}

func (m *watcherMgr) run() {
	r := m.registry
	defer func() {
		r.mu.Lock()
		if m.cleanupErr != nil && r.cleanupErr == nil {
			r.cleanupErr = m.cleanupErr
		}
		delete(r.watchers, m.serviceName)
		close(m.done)
		r.mu.Unlock()
	}()
	if m.initErr = r.ensureClient(); m.initErr != nil {
		close(m.ready)
		return
	}
	p := &vo.SubscribeParam{
		ServiceName:       m.serviceName,
		Clusters:          []string{r.opts.clusterName},
		GroupName:         r.opts.groupName,
		SubscribeCallback: m.callback,
	}
	defer func() {
		if m.cleanupErr = r.opts.client.Unsubscribe(p); m.cleanupErr != nil {
			log.Warnf("%s unsubscribe failed: %v", m.serviceName, m.cleanupErr)
		}
	}()
	// Subscribe first: the SDK need not replay the current snapshot on registration.
	m.initErr = r.opts.client.Subscribe(p)
	if m.initErr == nil {
		m.initErr = m.syncSnapshot()
	}
	close(m.ready)
	if m.initErr != nil {
		return
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-ticker.C:
			if err := m.syncSnapshot(); err != nil {
				log.Warnf("%s refresh failed: %v", m.serviceName, err)
			}
		}
	}
}

func (m *watcherMgr) syncSnapshot() error {
	m.registry.mu.Lock()
	revision := m.revision
	m.registry.mu.Unlock()
	services, err := m.registry.selectServices(m.serviceName)
	m.registry.mu.Lock()
	defer m.registry.mu.Unlock()
	if m.stopping || revision != m.revision {
		return nil
	}
	if err != nil {
		return err
	}
	m.publish(services)
	return nil
}

func (m *watcherMgr) callback(instances []model.Instance, err error) {
	if err != nil {
		log.Warnf("%s subscribe callback failed: %v", m.serviceName, err)
		return
	}
	// Parsing can overlap when SDK pushes and its background updater race.
	m.registry.mu.Lock()
	m.callbackID++
	id := m.callbackID
	m.registry.mu.Unlock()
	services, err := parseInstances(m.serviceName, instances)
	if err != nil {
		log.Warnf("%s instances parse failed: %v", m.serviceName, err)
		return
	}
	m.registry.mu.Lock()
	if !m.stopping && id == m.callbackID {
		m.publish(services)
	}
	m.registry.mu.Unlock()
}

// publish requires Registry.mu. Even an identical callback supersedes a read
// started before it, but periodic checks should not wake idle watchers.
func (m *watcherMgr) publish(services []*registry.ServiceInstance) {
	m.revision++
	if reflect.DeepEqual(m.serviceInstances, services) {
		return
	}
	m.serviceInstances = services
	for w := range m.watchers {
		w.signal()
	}
}

func (m *watcherMgr) services() ([]*registry.ServiceInstance, error) {
	m.registry.mu.Lock()
	if m.stopping {
		m.registry.mu.Unlock()
		return nil, errors.ErrWatcherStopped
	}
	snapshot := m.serviceInstances
	m.registry.mu.Unlock()
	return cloneServices(snapshot), nil
}

func cloneServices(instances []*registry.ServiceInstance) []*registry.ServiceInstance {
	services := make([]*registry.ServiceInstance, 0, len(instances))
	for _, ins := range instances {
		service := *ins
		service.Events = slices.Clone(ins.Events)
		service.Routes = slices.Clone(ins.Routes)
		service.Services = slices.Clone(ins.Services)
		service.Metadata = maps.Clone(ins.Metadata)
		services = append(services, &service)
	}
	return services
}
