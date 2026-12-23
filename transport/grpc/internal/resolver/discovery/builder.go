package discovery

import (
	"sync"

	iresolver "github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"github.com/dobyte/due/v2/cluster"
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
	b.UpdateParsed(iresolver.ParseInstances(instances), iresolver.Changes{Full: true})
}

func (b *Builder) UpdateParsed(instances []iresolver.Instance, changes iresolver.Changes) {
	n := len(changes.Services)
	if changes.Full {
		n = len(instances)
	} else if n == 0 {
		b.subscriptions.Refresh()
		return
	}
	// Count the winning tier before allocating address lists. Keep registry
	// order and include unchanged rows when rebuilding a shared service.
	type group struct {
		priority int
		count    int
	}
	var (
		groups = make(map[string]group, n)
		states = make(map[string]*resolver.State, n)
	)
	for _, instance := range instances {
		if instance.Address == "" {
			continue
		}
		priority := tier(instance.State)
		if priority == 0 {
			continue
		}
		for _, name := range instance.Services {
			if _, ok := changes.Services[name]; !changes.Full && !ok {
				continue
			}
			g := groups[name]
			if priority < g.priority {
				continue
			}
			if priority > g.priority {
				g = group{priority: priority}
			}
			g.count++
			groups[name] = g
		}
	}
	for name, g := range groups {
		states[name] = &resolver.State{Addresses: make([]resolver.Address, 0, g.count)}
	}
	for _, instance := range instances {
		if instance.Address == "" {
			continue
		}
		priority := tier(instance.State)
		for _, name := range instance.Services {
			if g, ok := groups[name]; ok && g.priority == priority {
				state := states[name]
				state.Addresses = append(state.Addresses, resolver.Address{Addr: instance.Address, BalancerAttributes: instance.Weight})
			}
		}
	}
	b.rw.Lock()
	if changes.Full {
		b.states = states
	} else {
		iresolver.Apply(b.states, states, changes.Services)
	}
	b.rw.Unlock()
	b.subscriptions.Refresh()
}

func tier(state string) int {
	switch state {
	case cluster.Work.String():
		return 3
	case cluster.Busy.String():
		return 2
	case cluster.Hang.String():
		return 1
	}
	return 0
}
