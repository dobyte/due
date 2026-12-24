package discovery

import (
	"sync"

	iresolver "github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc/resolver"
)

const scheme = "discovery"

// Builder is the resolver builder for service discovery mode.
//
// It obtains service instances from the registry and aggregates addresses by service name and
// instance state.
type Builder struct {
	rw            sync.RWMutex
	states        iresolver.Table
	subscriptions iresolver.Subscriptions
}

var _ resolver.Builder = &Builder{}

// NewBuilder returns a new builder for the service discovery resolver.
func NewBuilder() *Builder {
	return &Builder{states: make(iresolver.Table)}
}

// Build builds a resolver.
//
// It looks up the addresses for the service name in the cached states and pushes them.
func (b *Builder) Build(target resolver.Target, cc resolver.ClientConn, opts resolver.BuildOptions) (resolver.Resolver, error) {
	return b.subscriptions.Watch(target.URL.Host, cc, func() *resolver.State {
		b.rw.RLock()
		state := b.states.State(target.URL.Host)
		b.rw.RUnlock()
		return state
	}), nil
}

// OverrideAuthority supplies the host for Due targets, whose URL path is
// empty. gRPC gives explicit authority and credential options precedence.
func (*Builder) OverrideAuthority(target resolver.Target) string {
	return iresolver.Authority(target)
}

// Scheme returns the resolver scheme.
func (b *Builder) Scheme() string {
	return scheme
}

// UpdateStates updates the state of service instances and synchronizes it to each resolver.
//
// It groups instances by state (work/busy/hang), pushes the most available group first, and
// attaches the instance weight to the balancer attributes for weighted load balancing.
func (b *Builder) UpdateStates(instances []*registry.ServiceInstance) {
	b.UpdateParsed(iresolver.ParseInstances(instances), iresolver.Changes{Full: true})
}

func (b *Builder) UpdateParsed(instances []iresolver.Instance, changes iresolver.Changes) {
	b.rw.Lock()
	keys := b.states.Reconcile(instances, changes, true)
	b.rw.Unlock()
	b.subscriptions.Refresh(keys)
}
