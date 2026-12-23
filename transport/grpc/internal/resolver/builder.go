package resolver

import (
	"net"
	"net/url"
	"strconv"
	"strings"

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
	UpdateParsed(instances []Instance)
}

// Authority escapes the URL host (including IPv6 zones) for HTTP/2.
func Authority(target resolver.Target) string {
	u := url.URL{Host: target.URL.Host}
	return strings.TrimPrefix(u.String(), "//")
}

// Instance borrows the registry record only for the duration of an update.
// Both resolvers use the same validated address.
type Instance struct {
	*registry.ServiceInstance
	Address string
}

// ParseInstances validates each distinct endpoint once per registry snapshot.
func ParseInstances(instances []*registry.ServiceInstance) []Instance {
	var (
		result    = make([]Instance, 0, len(instances))
		addresses = make(map[string]string, len(instances))
	)
	for _, instance := range instances {
		if instance == nil {
			continue
		}
		address, seen := addresses[instance.Endpoint]
		if !seen {
			address, _ = InstanceAddress(instance.Endpoint)
			addresses[instance.Endpoint] = address
		}
		if address != "" {
			result = append(result, Instance{ServiceInstance: instance, Address: address})
		}
	}
	return result
}

// InstanceAddress filters malformed registry entries before tier selection.
// Custom endpoint schemes remain valid, except for the other Due transport.
func InstanceAddress(raw string) (string, bool) {
	// Routing needs only scheme and host. Avoid decoding the query map.
	ep, err := url.Parse(raw)
	if err != nil {
		log.Errorf("parse discovery endpoint failed: %v", err)
		return "", false
	}
	if ep.Scheme == "rpcx" {
		return "", false
	}
	addr := ep.Host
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
