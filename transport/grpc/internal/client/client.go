package client

import (
	"context"
	"hash/maphash"
	"math/bits"
	"sync/atomic"

	"google.golang.org/grpc"
)

// Client is a microservice client that wraps a gRPC connection and provides generic method
// invocation.
type Client struct {
	cc *grpc.ClientConn
}

// Paths depend only on the two names. The process-wide cache retains
// at most 64 KiB of path text, never a connection or a caller buffer.
// Concurrent replacements publish immutable entries atomically.
var paths = methodCache{seed: maphash.MakeSeed()}

type methodCache struct {
	seed  maphash.Seed
	slots [128]methodSlot
}

type methodSlot struct {
	entry     atomic.Pointer[methodPath]
	candidate atomic.Uint64
}

type methodPath struct {
	service string
	method  string
	path    string
}

// NewClient returns a new microservice client backed by the given gRPC client connection.
func NewClient(cc *grpc.ClientConn) *Client {
	return &Client{cc: cc}
}

// Call invokes a service method.
//
// It builds the full invocation path from service and method, and passes through any
// grpc.CallOption.
func (c *Client) Call(ctx context.Context, service, method string, args any, reply any, opts ...any) error {
	path := paths.fullMethod(service, method)
	switch len(opts) {
	case 0:
		return c.cc.Invoke(ctx, path, args, reply, []grpc.CallOption{}...)
	case 1:
		if o, ok := opts[0].(grpc.CallOption); ok {
			return c.cc.Invoke(ctx, path, args, reply, o)
		}
		return c.cc.Invoke(ctx, path, args, reply, []grpc.CallOption{}...)
	}
	options := make([]grpc.CallOption, 0, len(opts))
	for _, opt := range opts {
		if o, ok := opt.(grpc.CallOption); ok {
			options = append(options, o)
		}
	}
	return c.cc.Invoke(ctx, path, args, reply, options...)
}

func (c *methodCache) fullMethod(service, method string) string {
	switch {
	case service == "" && method == "":
		return ""
	case service == "":
		return "/" + method
	case method == "":
		return "/" + service
	case len(service)+len(method) > 510:
		return "/" + service + "/" + method
	}
	var (
		index = maphash.String(c.seed, service) ^ bits.RotateLeft64(maphash.String(c.seed, method), 1)
		slot  = &c.slots[index%uint64(len(c.slots))]
	)
	hit := slot.entry.Load()
	if hit != nil && hit.service == service && hit.method == method {
		return hit.path
	}
	// Slice the assembled path so small inputs cannot pin large caller strings.
	path := "/" + service + "/" + method
	// A single cold call must not evict a hot entry on a collision.
	if hit != nil && slot.candidate.Swap(index) != index {
		return path
	}
	slot.entry.Store(&methodPath{service: path[1 : len(service)+1], method: path[len(service)+2:], path: path})
	return path
}

// Client returns a shared connection owned by the transporter. Closing it
// affects all current users. The next NewClient call replaces a closed channel.
func (c *Client) Client() any {
	return c.cc
}
