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
	UpdateParsed(instances []Instance, changes Changes)
}

// Authority escapes the URL host (including IPv6 zones) for HTTP/2.
func Authority(target resolver.Target) string {
	u := url.URL{Host: target.URL.Host}
	return strings.TrimPrefix(u.String(), "//")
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
