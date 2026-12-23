package direct

import (
	"net"
	"sync"

	iresolver "github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc/resolver"
)

const scheme = "direct"

// Builder is the resolver builder for direct connection mode.
//
// It supports both direct://address and direct://instance_ID forms.
type Builder struct {
	rw            sync.RWMutex
	states        map[string]*resolver.State
	subscriptions iresolver.Subscriptions
}

var _ resolver.Builder = &Builder{}

// NewBuilder returns a new builder for the direct connection resolver.
func NewBuilder() *Builder {
	return &Builder{states: make(map[string]*resolver.State)}
}

// Build builds a resolver.
//
// An address is parsed directly as host:port, while an instance ID is looked up in the cached
// states.
func (b *Builder) Build(target resolver.Target, cc resolver.ClientConn, opts resolver.BuildOptions) (resolver.Resolver, error) {
	if _, _, err := net.SplitHostPort(target.URL.Host); err == nil {
		return iresolver.Fixed(cc, target.URL.Host), nil
	}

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
// It aggregates instance endpoints into address states keyed by instance ID, and pushes an empty
// state when an instance goes offline.
func (b *Builder) UpdateStates(instances []*registry.ServiceInstance) {
	b.UpdateParsed(iresolver.ParseInstances(instances), iresolver.Changes{Full: true})
}

func (b *Builder) UpdateParsed(instances []iresolver.Instance, changes iresolver.Changes) {
	n := len(changes.IDs)
	if changes.Full {
		n = len(instances)
	} else if n == 0 {
		b.subscriptions.Refresh()
		return
	}
	states := make(map[string]*resolver.State, n)
	for _, instance := range instances {
		if instance.Address == "" {
			continue
		}
		if _, ok := changes.IDs[instance.ID]; !changes.Full && !ok {
			continue
		}
		state := states[instance.ID]
		if state == nil {
			state = &resolver.State{}
			states[instance.ID] = state
		}
		state.Addresses = append(state.Addresses, resolver.Address{Addr: instance.Address})
	}

	b.rw.Lock()
	if changes.Full {
		b.states = states
	} else {
		iresolver.Apply(b.states, states, changes.IDs)
	}
	b.rw.Unlock()

	b.subscriptions.Refresh()
}
