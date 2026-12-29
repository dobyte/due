package node

import (
	"reflect"
	"sync"
)

type noRequest struct{}
type noResponse struct{}

// NoRequest skips parsing. The handler receives nil in the request position.
type NoRequest = *noRequest

// NoResponse skips the automatic reply. The handler receives nil in the response position.
type NoResponse = *noResponse

type messagePair[Req, Res any] struct {
	req Req
	res Res
}

// Actors can register handlers concurrently at runtime. Cache only typed pools,
// never the callbacks or their receivers. Dispatch uses the captured pool directly.
var handlerPools sync.Map // map[reflect.Type]*sync.Pool

// Handle adapts a typed function to a RouteHandler. It parses the request before
// the call and sends the response on normal return, including an early return.
// Use NoRequest to skip parsing and NoResponse for manual or conditional replies.
//
// Unless NoPool is set, messages are borrowed for the call. Do not retain them in
// Context.Defer, timers or other goroutines. Use Async to run the entire handler
// in a task. Do not transfer the Context with Task or Next inside an automatic
// response handler. A nil function produces a nil RouteHandler.
func Handle[Req, Res any](handler func(Context, *Req, *Res), opts ...HandlerOption) RouteHandler {
	if handler == nil {
		return nil
	}

	var (
		options handlerOptions
		run     RouteHandler
	)
	for _, opt := range opts {
		if opt != nil {
			opt.apply(&options)
		}
	}
	if options.onError == nil {
		options.onError = defaultHandlerError
	}

	run = typedHandler(handler, options)
	if options.async {
		return func(ctx Context) { ctx.Task(run) }
	}
	return run
}

// Resolve the message shape once. Only the active fields need storage.
func typedHandler[Req, Res any](handler func(Context, *Req, *Res), opts handlerOptions) RouteHandler {
	var (
		skipRequest  = reflect.TypeFor[*Req]() == reflect.TypeFor[NoRequest]()
		skipResponse = reflect.TypeFor[*Res]() == reflect.TypeFor[NoResponse]()
	)
	switch {
	case skipRequest && skipResponse:
		return func(ctx Context) { handler(ctx, nil, nil) }
	case skipRequest:
		return withMessage(opts.noPool, func(ctx Context, res *Res) {
			handler(ctx, nil, res)
			if err := ctx.Response(res); err != nil {
				opts.onError(ctx, HandlerResponseError, err)
			}
		})
	case opts.reuseProtoBytes && !opts.noPool:
		return withMessage(false, func(ctx Context, pair *messagePair[Req, Res]) {
			if skipResponse {
				runProtoHandler(ctx, &pair.req, nil, handler, opts.onError)
			} else {
				runProtoHandler(ctx, &pair.req, &pair.res, handler, opts.onError)
			}
		})
	case skipResponse:
		return withMessage(opts.noPool, func(ctx Context, req *Req) {
			if err := ctx.Parse(req); err != nil {
				opts.onError(ctx, HandlerParseError, err)
				return
			}
			handler(ctx, req, nil)
		})
	default:
		run := func(ctx Context, req *Req, res *Res) {
			if err := ctx.Parse(req); err != nil {
				opts.onError(ctx, HandlerParseError, err)
				return
			}
			handler(ctx, req, res)
			if err := ctx.Response(res); err != nil {
				opts.onError(ctx, HandlerResponseError, err)
			}
		}
		if opts.noPool {
			// Retaining one message must not keep the other message alive.
			return func(ctx Context) { run(ctx, new(Req), new(Res)) }
		}
		return withMessage(false, func(ctx Context, pair *messagePair[Req, Res]) {
			run(ctx, &pair.req, &pair.res)
		})
	}
}

func handlerPool[T any]() *sync.Pool {
	key := reflect.TypeFor[T]()
	if pool, ok := handlerPools.Load(key); ok {
		return pool.(*sync.Pool)
	}
	pool, _ := handlerPools.LoadOrStore(key, &sync.Pool{New: func() any { return new(T) }})
	return pool.(*sync.Pool)
}

func withMessage[T any](noPool bool, run func(Context, *T)) RouteHandler {
	if noPool {
		return func(ctx Context) { run(ctx, new(T)) }
	}

	pool := handlerPool[T]()
	return func(ctx Context) {
		msg := pool.Get().(*T)
		// Context.Defer can be canceled and runs after the handler returns.
		// A Go defer also clears partial decodes and handles panics.
		defer func() {
			var zero T
			*msg = zero
			pool.Put(msg)
		}()
		run(ctx, msg)
	}
}
