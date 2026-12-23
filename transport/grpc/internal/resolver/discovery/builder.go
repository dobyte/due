package discovery

import (
	"sync"

	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/wrr"
	iresolver "github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc/attributes"
	"google.golang.org/grpc/resolver"
)

const scheme = "discovery"

// Builder is the resolver builder for service discovery mode.
//
// It obtains service instances from the registry and aggregates addresses by service name and
// instance state.
type Builder struct {
	rw            sync.RWMutex
	states        map[string]*resolver.State
	subscriptions iresolver.Subscriptions
}

var _ resolver.Builder = &Builder{}

// NewBuilder returns a new builder for the service discovery resolver.
func NewBuilder() *Builder {
	return &Builder{states: make(map[string]*resolver.State)}
}

// Build builds a resolver.
//
// It looks up the addresses for the service name in the cached states and pushes them.
func (b *Builder) Build(target resolver.Target, cc resolver.ClientConn, opts resolver.BuildOptions) (resolver.Resolver, error) {
	return b.subscriptions.Watch(cc, func() *resolver.State {
		b.rw.RLock()
		state := b.states[target.URL.Host]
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
	b.UpdateParsed(iresolver.ParseInstances(instances))
}

func (b *Builder) UpdateParsed(instances []iresolver.Instance) {
	// Select the highest available tier independently per service, retaining
	// registry order within that tier. A better tier replaces the whole list.
	var (
		states     = make(map[string]*resolver.State, len(instances))
		priorities = make(map[string]int, len(instances))
	)
	for _, instance := range instances {
		var (
			priority int
			addr     = resolver.Address{Addr: instance.Address}
		)
		switch instance.State {
		case cluster.Work.String():
			priority = 3
		case cluster.Busy.String():
			priority = 2
		case cluster.Hang.String():
			priority = 1
		default:
			continue
		}

		for _, service := range instance.Services {
			if priorities[service] > priority {
				continue
			}
			if addr.BalancerAttributes == nil {
				// Attributes are immutable and shared by this instance's services.
				addr.BalancerAttributes = attributes.New(wrr.WeightAttrKey, uint32(max(1, instance.Weight)))
			}
			if priorities[service] < priority {
				priorities[service] = priority
				states[service] = &resolver.State{}
			}
			state := states[service]
			state.Addresses = append(state.Addresses, addr)
		}
	}

	b.rw.Lock()
	b.states = states
	b.rw.Unlock()

	b.subscriptions.Refresh()
}
