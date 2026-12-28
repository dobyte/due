package node

import "github.com/dobyte/due/v2/log"

// HandlerErrorStage identifies the operation that failed in Handle.
type HandlerErrorStage uint8

const (
	// HandlerParseError indicates that Context.Parse failed before the handler ran.
	HandlerParseError HandlerErrorStage = iota + 1
	// HandlerResponseError indicates that the automatic Context.Response failed.
	HandlerResponseError
)

// HandlerErrorFunc reports a decoding or response error in the handler's execution context.
type HandlerErrorFunc func(ctx Context, stage HandlerErrorStage, err error)

type handlerOptions struct {
	async           bool
	noPool          bool
	reuseProtoBytes bool
	onError         HandlerErrorFunc
}

// HandlerOption configures a typed route handler at registration time.
// Async and NoPool can be passed separately or combined with |.
type HandlerOption interface {
	apply(*handlerOptions)
}

type handlerFlag uint8

const (
	// Async runs parsing, handling, responding and cleanup in a single Context.Task.
	// The task can run concurrently with other requests, even on an Actor.
	Async handlerFlag = 1 << iota
	// NoPool allocates independent messages and leaves them intact after the call.
	// It does not extend the lifetime of the Context or the incoming buffer.
	NoPool
	// ReuseProtoBytes borrows writable storage for a single proto3 bytes
	// field with the built-in protobuf codec. Copy the bytes to keep them
	// after the call. NoPool disables this option.
	ReuseProtoBytes
)

func (flag handlerFlag) apply(opts *handlerOptions) {
	opts.async = opts.async || flag&Async != 0
	opts.noPool = opts.noPool || flag&NoPool != 0
	opts.reuseProtoBytes = opts.reuseProtoBytes || flag&ReuseProtoBytes != 0
}

type handlerErrorOption struct {
	fn HandlerErrorFunc
}

func (o handlerErrorOption) apply(opts *handlerOptions) {
	opts.onError = o.fn
}

// WithHandlerError replaces the default error logger. The last callback wins.
// A nil callback restores the default. Failed responses are never retried.
func WithHandlerError(fn HandlerErrorFunc) HandlerOption {
	return handlerErrorOption{fn: fn}
}

func defaultHandlerError(ctx Context, stage HandlerErrorStage, err error) {
	if stage == HandlerParseError {
		log.Errorf("parse request failed, route = %d: %v", ctx.Route(), err)
		return
	}
	log.Errorf("send response failed, route = %d: %v", ctx.Route(), err)
}
