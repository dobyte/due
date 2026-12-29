package client

import (
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"google.golang.org/grpc"
)

// LiteralTarget recognizes an explicit address with a usable TCP port.
func LiteralTarget(target string) bool {
	raw, direct := directHost(target)
	if !direct {
		return false
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil || host == "" {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n != 0
}

// InstanceTarget recognizes the Due instance ID form, including UUIDs.
func InstanceTarget(target string) bool {
	id, ok := directHost(target)
	return ok && id != "" && !strings.ContainsAny(id, ":/?#@[]")
}

func directHost(target string) (string, bool) {
	scheme, raw, ok := strings.Cut(target, "://")
	if !ok || !strings.EqualFold(scheme, "direct") {
		return "", false
	}
	if i := strings.IndexAny(raw, "/?#"); i >= 0 {
		raw = raw[:i]
	}
	return raw, true
}

func targetScheme(target string) (string, bool) {
	scheme, _, ok := strings.Cut(target, ":")
	scheme = strings.ToLower(scheme)
	if !ok || (scheme != "direct" && scheme != "discovery") {
		return "", true
	}
	u, err := url.Parse(target)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") {
		return scheme, false
	}
	return scheme, scheme == "discovery" || LiteralTarget(target) || InstanceTarget(target)
}

// Limit the shortcut to an unambiguous IPv4 address and a plain query.
// Escapes, fragments and non-ASCII input still go through url.Parse.
func plainDirectQuery(host, query string) bool {
	if len(host) < len("0.0.0.0:1") || host[0] < '0' || host[0] > '9' || !strings.Contains(host, ":") {
		return false
	}
	for i := range len(query) {
		if query[i] < '!' || query[i] > '~' || query[i] == '%' || query[i] == '#' {
			return false
		}
	}
	ap, err := netip.ParseAddrPort(host)
	return err == nil && ap.Addr().Is4() && ap.Port() != 0
}

// Built-in resolvers read only the host. Leave other schemes and native
// overrides alone: their path, query and fragment can affect routing.
func (b *Builder) cacheTarget(target string) string {
	scheme, raw, ok := strings.Cut(target, "://")
	if !ok || (!strings.EqualFold(scheme, "direct") && !strings.EqualFold(scheme, "discovery")) {
		return target
	}
	end := strings.IndexAny(raw, "/?#")
	if end < 0 && (scheme == "direct" || scheme == "discovery") {
		return target
	}
	name := scheme
	if scheme != "direct" || end < 0 || raw[end] != '?' || !plainDirectQuery(raw[:end], raw[end+1:]) {
		var valid bool
		name, valid = targetScheme(target)
		if !valid || (name == "discovery" && !b.discoveryReady.Load()) {
			return target
		}
	}
	if b.nativeResolver(name, target) {
		return target
	}
	if end >= 0 {
		if name == scheme {
			return target[:len(scheme)+3+end]
		}
		raw = raw[:end]
	}
	return name + "://" + raw
}

// DialOption is opaque. For aliases only, ask gRPC whether the user's
// options already resolve this scheme without the built-in builders.
// NewClient stays idle: this neither dials nor starts a resolver.
func (b *Builder) nativeResolver(scheme, target string) bool {
	if b.nativeSchemes == nil {
		return false
	}
	probe, ok := b.nativeSchemes.Load(scheme)
	if !ok {
		probe, _ = b.nativeSchemes.LoadOrStore(scheme, sync.OnceValue(func() bool {
			cc, err := grpc.NewClient(target, b.nativeOpts...)
			if err != nil {
				// Preserve this target and allow the next call to retry.
				b.nativeSchemes.Delete(scheme)
				return true
			}
			native := strings.HasPrefix(cc.CanonicalTarget(), scheme+":")
			_ = cc.Close()
			return native
		}))
	}
	return probe.(func() bool)()
}
