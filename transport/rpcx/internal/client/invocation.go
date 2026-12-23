package client

import (
	"context"
	"maps"
	"reflect"
	"sync"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/petermattis/goid"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/share"
)

type invocation struct {
	client    *Client
	plugins   *routingPlugins
	hooks     callHooks
	service   string
	method    string
	args      any
	replyType reflect.Type
	admission *admission
	caller    int64 // synchronous caller before Failbackup launches goroutines
}

// Only the first application admission decision is shared by concurrent
// attempts. A rejected call must not get a second chance via a backup.
type admission struct {
	once sync.Once
	err  error
}

func (i *invocation) preCall(ctx *share.Context) error {
	if a := i.admission; a != nil {
		first := false
		a.once.Do(func() {
			first = true
			a.err = i.plugins.DoPreCall(ctx, i.service, i.method, i.args)
		})
		if first || a.err != nil {
			return a.err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return i.plugins.DoPreCall(ctx, i.service, i.method, i.args)
}

type outcome struct {
	reply     any
	metadata  map[string]string
	err       error
	post      *share.Context
	attempted bool // Passed admission, even when there are no plugins.
	peer      *peer
	retry     bool // transport failure, never an application rejection
}

func (i *invocation) run(ctx context.Context) outcome {
	var (
		result  outcome
		retries int
		address string
		b       = i.client.builder
		mode    = b.opts.FailMode
	)
	req, _ := ctx.Value(requestKey()).(map[string]string)
	if mode == cli.Failbackup {
		return i.backup(ctx, req)
	}
	if mode == cli.Failtry || mode == cli.Failover {
		retries = b.dialOpts.Retries
	}
	// Reuse the selected address (and its auth metadata) only for Failtry.
	if req == nil {
		req = make(map[string]string)
	}
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			return outcome{err: err}
		}
		result = i.invoke(ctx, req, &address)
		i.postCall(result)
		if !result.retry || n >= retries || ctx.Err() != nil {
			return result
		}
		if mode == cli.Failover {
			address = ""
		}
		if delay := b.dialOpts.RetryInterval; delay > 0 {
			select {
			case <-ctx.Done():
				return outcome{err: ctx.Err()}
			case <-time.After(delay):
			}
		}
	}
}

func (i *invocation) postCall(r outcome) {
	if r.peer != nil {
		r.peer.release()
	}
	if r.post != nil {
		i.plugins.DoPostCall(r.post, i.service, i.method, i.args, r.reply, r.err)
	}
}

// Publish completion before running PostCall. A slow callback cannot start a
// second RPC or turn an acknowledged response into a cancellation. Join the
// callbacks before exposing their reply and metadata to the caller.
func (i *invocation) backup(parent context.Context, req map[string]string) outcome {
	type completion struct {
		outcome
		index int
	}
	var (
		first   completion
		wg      sync.WaitGroup
		stops   [2]context.CancelFunc
		results = make(chan completion, 2)
		timer   = time.NewTimer(i.client.builder.dialOpts.BackupLatency)
		launch  = func(index int) {
			ctx, cancel := context.WithCancel(parent)
			stops[index] = cancel
			wg.Go(func() {
				var (
					address string
					r       outcome
					local   = make(map[string]string, len(req)+2)
				)
				defer cancel()
				maps.Copy(local, req)
				r = i.invoke(ctx, local, &address)
				results <- completion{outcome: r, index: index}
				i.postCall(r)
			})
		}
	)
	defer timer.Stop()
	defer wg.Wait()
	if i.hooks.prePost {
		i.admission = &admission{}
	}
	i.caller = goid.Get()
	launch(0)
	select {
	case first = <-results:
	case <-timer.C:
		// Prefer an already completed primary if both events are ready.
		select {
		case first = <-results:
		default:
			if parent.Err() != nil {
				return (<-results).outcome
			}
			launch(1)
			first = <-results
			if first.confirmed() {
				stops[1-first.index]()
				return first.outcome
			}
			// An attempt-local failure cannot invalidate a sibling already in flight.
			second := <-results
			if !second.attempted && first.attempted && parent.Err() == nil {
				return first.outcome
			}
			return second.outcome
		}
	}
	// Do not replay a dispatched RPC that failed before the backup timer.
	if first.attempted || !first.retry || parent.Err() != nil {
		return first.outcome
	}
	launch(1)
	return (<-results).outcome
}

func (r outcome) confirmed() bool {
	var serviceErr cli.ServiceError
	return r.err == nil || (errors.As(r.err, &serviceErr) && serviceErr.IsServiceError())
}

func (i *invocation) invoke(ctx context.Context, req map[string]string, address *string) outcome {
	var (
		err        error
		result     outcome
		prepareCtx context.Context
	)
	if err = ctx.Err(); err != nil {
		return outcome{err: err}
	}
	ctx = context.WithValue(ctx, requestKey(), req)
	if _, ok := ctx.Value(responseKey()).(map[string]string); ok {
		result.metadata = make(map[string]string)
		ctx = context.WithValue(ctx, responseKey(), result.metadata)
	}
	if *address == "" {
		*address, err = i.client.selectPeer(ctx, i.service, i.method, i.args)
		if err != nil {
			return outcome{err: err, retry: !errors.Is(err, cli.ErrXClientNoServer) || i.client.builder.opts.FailMode == cli.Failbackup}
		}
	}
	peer, err := i.connect(ctx, *address)
	if err != nil {
		// A socket or TLS deadline can expire before the caller's deadline.
		return outcome{err: err, retry: ctx.Err() == nil}
	}
	// Publish the outcome before releasing the last reference. Retiring a
	// connection can synchronously invoke slow close callbacks.
	result.peer = peer
	if i.hooks.prePost {
		shared := share.NewContext(ctx)
		shared.SetValue(requestKey(), maps.Clone(req))
		if err = i.preCall(shared); err != nil {
			result.err = err
			return result
		}
		result.post = shared
		prepareCtx = shared
	} else {
		prepareCtx = ctx
	}
	if i.replyType != nil {
		result.reply = reflect.New(i.replyType).Interface()
	}
	result.attempted = true
	msg, err := i.prepare(prepareCtx, peer.seq.Add(1)-1)
	if err != nil {
		result.err = err
		return result
	}
	r := peer.exchange(ctx, msg, result.reply)
	if !i.hooks.beforeEncode {
		// exchange has finished writing even if a canceled reader is still decoding.
		msg.Reset()
		requestMessages.Put(msg)
	}
	result.err = r.err
	if result.metadata != nil && len(r.metadata) > 0 {
		maps.Copy(result.metadata, r.metadata)
		result.metadata[share.ServerAddress] = peer.conn.RemoteAddr().String()
	}
	// A canceled reader may still be decoding into its private object.
	if result.err != nil {
		result.reply = nil
		if result.post != nil && i.replyType != nil {
			result.reply = reflect.New(i.replyType).Interface()
		}
		if ctx.Err() != nil && !result.confirmed() {
			result.err = ctx.Err()
		}
		result.retry = ctx.Err() == nil && !result.confirmed() &&
			!errors.Is(result.err, context.Canceled) && !errors.Is(result.err, context.DeadlineExceeded)
	}
	return result
}
