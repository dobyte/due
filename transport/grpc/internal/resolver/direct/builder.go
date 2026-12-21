package direct

import (
	"net"
	"sync"

	iresolver "github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/log"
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

// Scheme returns the resolver scheme.
func (b *Builder) Scheme() string {
	return scheme
}

// UpdateStates updates the state of service instances and synchronizes it to each resolver.
//
// It aggregates instance endpoints into address states keyed by instance ID, and pushes an empty
// state when an instance goes offline.
func (b *Builder) UpdateStates(instances []*registry.ServiceInstance) {
	states := make(map[string]*resolver.State, len(instances))
	for _, instance := range instances {
		if instance == nil {
			continue
		}
		ep, err := endpoint.ParseEndpoint(instance.Endpoint)
		if err != nil {
			log.Errorf("parse discovery endpoint failed: %v", err)
			continue
		}
		// Keep legacy custom schemes, but never route to the other Due transport.
		if ep.Scheme() == "rpcx" {
			continue
		}

		if state, ok := states[instance.ID]; ok {
			state.Addresses = append(state.Addresses, resolver.Address{Addr: ep.Address()})
		} else {
			states[instance.ID] = &resolver.State{Addresses: []resolver.Address{{Addr: ep.Address()}}}
		}
	}

	b.rw.Lock()
	b.states = states
	b.rw.Unlock()

	b.subscriptions.Refresh()
}
