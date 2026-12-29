package client

import (
	"context"
	"maps"
	"reflect"
	"sync"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/share"
)

// Client is a microservice client that wraps an rpcx client and provides generic method invocation.
type Client struct {
	cli       *cli.OneClient
	builder   *Builder
	discovery *poolDiscovery
}

// Call invokes a service method. A non-nil reply must be a writable pointer.
// Decoders receive a fresh zero value, which replaces the reply only on success.
func (c *Client) Call(ctx context.Context, service, method string, args any, reply any, opts ...any) error {
	var (
		call      invocation
		result    outcome
		replyType reflect.Type
		stop      func() bool
		b         = c.builder
		dst       = reflect.ValueOf(reply)
	)
	b.poolMu.RLock()
	if b.closed || b.ctx.Err() != nil {
		b.poolMu.RUnlock()
		return errors.ErrClientClosed
	}
	if err := ctx.Err(); err != nil {
		b.poolMu.RUnlock()
		return err
	}
	if reply != nil && (dst.Kind() != reflect.Pointer || dst.IsNil()) {
		b.poolMu.RUnlock()
		return errors.ErrInvalidArgument
	}
	plugins, _ := c.cli.GetPlugins().(*routingPlugins)
	b.poolRefs.Add(1)
	b.poolMu.RUnlock()
	defer b.releasePools()

	// Propagate shutdown without holding a builder lock during network I/O.
	ctx, cancel := context.WithCancel(ctx)
	stop = context.AfterFunc(b.ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()
	payload, err := b.encode(ctx, args)
	if err != nil {
		return err
	}

	ctx, publish := isolateMetadata(ctx)
	defer publish()
	if plugins == nil {
		plugins = c.wrapPlugins()
	}
	if reply != nil {
		replyType = dst.Elem().Type()
	}
	call = invocation{client: c, plugins: plugins, hooks: plugins.callHooks(), service: service, method: method, args: payload, replyType: replyType}
	result = call.run(ctx)
	if meta, ok := ctx.Value(responseKey()).(map[string]string); ok {
		maps.Copy(meta, result.metadata)
	}
	if result.err == nil && reply != nil {
		dst.Elem().Set(reflect.ValueOf(result.reply).Elem())
	}
	return result.err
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

// Request and response maps may alias, even across distinct builders.
// Keep SDK writes private and serialize only the snapshot and merge.
var (
	metadataMu sync.Mutex
	// Reuse the interface values passed to context.Value and WithValue.
	// The SDK exposes variables, so honor keys replaced during startup.
	defaultRequestKey  any = share.ReqMetaDataKey
	defaultResponseKey any = share.ResMetaDataKey
)

func requestKey() any {
	if share.ReqMetaDataKey != defaultRequestKey.(share.ContextKey) {
		return share.ReqMetaDataKey
	}
	return defaultRequestKey
}

func responseKey() any {
	if share.ResMetaDataKey != defaultResponseKey.(share.ContextKey) {
		return share.ResMetaDataKey
	}
	return defaultResponseKey
}

func isolateMetadata(ctx context.Context) (context.Context, func()) {
	req, hasReq := ctx.Value(requestKey()).(map[string]string)
	res, hasRes := ctx.Value(responseKey()).(map[string]string)
	if hasReq {
		local := make(map[string]string)
		metadataMu.Lock()
		maps.Copy(local, req)
		metadataMu.Unlock()
		delete(local, share.ServerTimeout)
		ctx = context.WithValue(ctx, requestKey(), local)
	}
	if !hasRes {
		return ctx, func() {}
	}
	result := make(map[string]string)
	return context.WithValue(ctx, responseKey(), result), func() {
		if res != nil && len(result) != 0 {
			metadataMu.Lock()
			maps.Copy(res, result)
			metadataMu.Unlock()
		}
	}
}
