package client

import (
	"context"
	"maps"
	"reflect"
	"sync"
	"time"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/share"
)

type invocation struct {
	client    *Client
	plugins   *routingPlugins
	service   string
	method    string
	args      any
	replyType reflect.Type
}

type outcome struct {
	reply    any
	metadata map[string]string
	err      error
	started  bool
}

func (i *invocation) run(ctx context.Context) outcome {
	var (
		result  outcome
		retries int
		address string
		b       = i.client.builder
		mode    = b.opts.FailMode
	)
	req, _ := ctx.Value(share.ReqMetaDataKey).(map[string]string)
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
		if result.err == nil || n >= retries || !retryable(result.err) {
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

func retryable(err error) bool {
	var serviceErr cli.ServiceError
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, cli.ErrXClientNoServer) && !(errors.As(err, &serviceErr) && serviceErr.IsServiceError())
}

// Each attempt owns a reply, a cancellation barrier and its response metadata.
// Cancel and join the losing attempt before releasing the pool reference.
func (i *invocation) backup(parent context.Context, req map[string]string) outcome {
	var (
		wg      sync.WaitGroup
		results = make(chan outcome, 2) // each of the two attempts can always finish
		timer   = time.NewTimer(i.client.builder.dialOpts.BackupLatency)
	)
	defer timer.Stop()
	ctx, cancel := context.WithCancel(parent)
	defer func() {
		cancel()
		wg.Wait()
	}()
	launch := func() {
		wg.Go(func() {
			var (
				address string
				local   = make(map[string]string, len(req)+2)
			)
			maps.Copy(local, req)
			results <- i.invoke(ctx, local, &address)
		})
	}
	launch()
	select {
	case <-ctx.Done():
		return outcome{err: ctx.Err()}
	case r := <-results:
		if r.started || ctx.Err() != nil {
			return r
		}
		// The first dial failed. The backup is the only remaining attempt.
		launch()
		return <-results
	case <-timer.C:
	}
	launch()
	select {
	case <-ctx.Done():
		return outcome{err: ctx.Err()}
	case r := <-results:
		if r.started {
			return r
		}
		// Selection or connection failure says nothing about the other RPC.
		return <-results
	}
}

func (i *invocation) invoke(ctx context.Context, req map[string]string, address *string) outcome {
	var (
		err       error
		wireReply any
		result    outcome
		shared    *share.Context
		args      = i.args
	)
	if err = ctx.Err(); err != nil {
		return outcome{err: err}
	}
	ctx = context.WithValue(ctx, share.ReqMetaDataKey, req)
	if _, ok := ctx.Value(share.ResMetaDataKey).(map[string]string); ok {
		result.metadata = make(map[string]string)
		ctx = context.WithValue(ctx, share.ResMetaDataKey, result.metadata)
	}
	if *address == "" {
		*address, err = i.client.selectPeer(ctx, i.service, i.method, i.args)
		if err != nil {
			return outcome{err: err}
		}
	}
	conn, err := i.client.connect(ctx, i.service, *address, i.plugins)
	if err != nil {
		return outcome{err: err}
	}

	// Run application plugins before installing the barrier. They can reject
	// the call or replace all request metadata without stranding an attempt.
	shared = share.NewContext(ctx)
	shared.SetValue(share.ReqMetaDataKey, maps.Clone(req))
	if err = i.plugins.DoPreCall(shared, i.service, i.method, i.args); err != nil {
		return outcome{err: err}
	}
	shared.Context = context.WithValue(shared.Context, guardedCall{}, true)
	if err = i.plugins.guard.PreCall(shared, i.service, i.method, i.args); err != nil {
		return outcome{err: err}
	}

	if i.replyType != nil {
		result.reply = reflect.New(i.replyType).Interface()
		wireReply = result.reply
	}
	if encoded, ok := args.(*encodedRequest); ok {
		local := *encoded
		local.ctx = ctx
		args = &local
		if result.reply != nil {
			wireReply = &guardedReply{dst: result.reply}
		}
	}
	result.started = true
	result.err = conn.Call(shared, i.service, i.method, args, wireReply)
	i.plugins.guard.PostCall(shared, i.service, i.method, i.args, result.reply, result.err)
	// Only SDK success synchronizes access to the decoder. A local decode
	// failure after a response must never replay an acknowledged operation.
	if decoded, ok := wireReply.(*guardedReply); ok && result.err == nil && decoded.err != nil {
		result.err = cli.NewServiceError(decoded.err.Error())
	}
	// A canceled call can still be decoding into its private object.
	if result.err != nil && i.replyType != nil {
		result.reply = reflect.New(i.replyType).Interface()
	}
	i.plugins.DoPostCall(shared, i.service, i.method, i.args, result.reply, result.err)
	return result
}
