package client

import (
	"context"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
)

// Client is a microservice client that wraps an rpcx client and provides generic method invocation.
type Client struct {
	cli     *cli.OneClient
	builder *Builder
}

// Call invokes a service method.
func (c *Client) Call(ctx context.Context, service, method string, args any, reply any, opts ...any) error {
	b := c.builder
	b.poolMu.RLock()
	if b.closed || b.ctx.Err() != nil {
		b.poolMu.RUnlock()
		return errors.ErrClientClosed
	}
	if err := ctx.Err(); err != nil {
		b.poolMu.RUnlock()
		return err
	}
	b.poolRefs.Add(1)
	b.poolMu.RUnlock()
	defer b.releasePools()

	// Propagate shutdown without holding a builder lock during network I/O.
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(b.ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()
	// Only Due calls use the registration barrier. Native OneClient calls
	// may supply a shared rpcx context with a different lifetime.
	return c.cli.Call(context.WithValue(ctx, guardedCall{}, true), service, method, args, reply)
}

// Client returns the underlying rpcx client.
func (c *Client) Client() any {
	return c.cli
}

// OneClient can lazily create an XClient even after OneClient.Close. Do not
// expose addresses to a new service through a previously obtained native handle.
type poolDiscovery struct {
	cli.ServiceDiscovery
	done <-chan struct{}
}

func (d *poolDiscovery) Clone(service string) (cli.ServiceDiscovery, error) {
	select {
	case <-d.done:
		// RPCX stores a nil XClient on Clone errors and panics closing it.
		// An empty, non-watching discovery is safe to close and cannot dial a peer.
		return emptyDiscovery{d.ServiceDiscovery}, nil
	default:
		return d.ServiceDiscovery.Clone(service)
	}
}

type emptyDiscovery struct{ cli.ServiceDiscovery }

func (emptyDiscovery) GetServices() []*cli.KVPair       { return nil }
func (emptyDiscovery) WatchService() chan []*cli.KVPair { return nil }
