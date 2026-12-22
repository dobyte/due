package resolver

import (
	"net"
	"strconv"

	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc/resolver"
)

// Builder is the resolver builder interface.
//
// It extends the standard gRPC resolver builder with the ability to update the state of service
// instances.
type Builder interface {
	resolver.Builder
	// UpdateStates updates the resolver state.
	UpdateStates(instances []*registry.ServiceInstance)
}

// InstanceAddress filters malformed registry entries before tier selection.
// Custom endpoint schemes remain valid, except for the other Due transport.
func InstanceAddress(raw string) (string, bool) {
	ep, err := endpoint.ParseEndpoint(raw)
	if err != nil {
		log.Errorf("parse discovery endpoint failed: %v", err)
		return "", false
	}
	if ep.Scheme() == "rpcx" {
		return "", false
	}
	addr := ep.Address()
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return "", false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return "", false
	}
	return addr, true
}
