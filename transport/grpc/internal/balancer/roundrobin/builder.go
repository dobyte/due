// Package roundrobin validates resolver metadata before delegating to grpc-go.
package roundrobin

import (
	"github.com/dobyte/due/transport/grpc/v2/internal/balancer/backend"
	"google.golang.org/grpc/balancer"
	native "google.golang.org/grpc/balancer/roundrobin"
)

// Use a separate policy name so other gRPC clients keep their native policy.
func init() {
	balancer.Register(builder{})
}

type builder struct{}

func (builder) Name() string { return "due_round_robin" }

func (builder) Build(cc balancer.ClientConn, opts balancer.BuildOptions) balancer.Balancer {
	return &policy{Balancer: balancer.Get(native.Name).Build(cc, opts)}
}

type policy struct {
	balancer.Balancer
}

func (p *policy) UpdateClientConnState(state balancer.ClientConnState) error {
	state.ResolverState = backend.TransportState(state.ResolverState)
	return p.Balancer.UpdateClientConnState(state)
}
