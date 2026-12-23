package client

import (
	"net"
	"net/url"
	"strconv"
	"strings"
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
	scheme, _, ok := strings.Cut(target, "://")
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
