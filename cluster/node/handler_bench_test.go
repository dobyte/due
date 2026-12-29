package node

import (
	"strconv"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/encoding"
	"github.com/dobyte/due/v2/encoding/json"
	"github.com/dobyte/due/v2/encoding/proto"
	"github.com/dobyte/due/v2/errors"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Exercise the normal codec and packet writer without a live gateway.
type handlerBenchContext struct {
	*request
}

// Exercise request.Response up to endpoint resolution without a live gateway.
func BenchmarkGatewayResponseLookup(b *testing.B) {
	var (
		n   = NewNode(WithCodec(proto.DefaultCodec))
		r   = &request{node: n, ctx: b.Context(), gid: "missing-gate", cid: 42, route: 1, seq: 1}
		msg = wrapperspb.Int64(42)
	)
	defer n.cancel()
	setWorking(n)
	b.ReportAllocs()
	for b.Loop() {
		if err := r.Response(msg); err != errors.ErrNotFoundEndpoint {
			b.Fatal(err)
		}
	}
}

func BenchmarkHookSnapshot(b *testing.B) {
	for _, kind := range []string{"contiguous", "segmented", "decrypted"} {
		b.Run(kind, func(b *testing.B) {
			var (
				raw = make([]byte, 4096)
				r   = &request{node: newTestRequestNode(), message: raw}
			)
			if kind == "segmented" {
				r.message = buffer.NewNocopyBuffer(raw[:2048], raw[2048:])
			} else if kind == "decrypted" {
				r.plaintext = make([]byte, len(raw))
			}
			defer r.release()
			b.ReportAllocs()
			for b.Loop() {
				r.clone(true).release()
			}
		})
	}
}

// Round-trip a typed payload through both local queues with one request in flight.
func BenchmarkTypedActorRoundTrip(b *testing.B) {
	for _, size := range []int{8, 1024, 4096} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			var (
				n    = NewNode(WithCodec(proto.DefaultCodec))
				done = make(chan int, 1)
				msg  = &cluster.Message{Route: 1, Seq: 1, Data: wrapperspb.Bytes(make([]byte, size))}
			)
			defer n.cancel()
			n.router.AddRouteHandler(1, Handle(func(_ Context, req, res *wrapperspb.BytesValue) {
				res.Value = req.Value
			}))
			setWorking(n)
			actor, err := n.Proxy().Spawn(newStubProcessorCreator(), WithActorKind("bench"), WithActorID("1"))
			if err != nil {
				b.Fatal(err)
			}
			defer actor.Destroy()
			actor.AddRouteHandler(1, Handle(func(_ Context, req *wrapperspb.BytesValue, _ NoResponse) {
				done <- len(req.Value)
			}))
			if err := actor.Invoke(func() {}, true); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if err := actor.Push(42, msg); err != nil {
					b.Fatal(err)
				}
				n.router.handle(<-n.router.receive())
				if <-done != size {
					b.Fatal("unexpected reply size")
				}
			}
		})
	}
}

func BenchmarkRouteStages(b *testing.B) {
	for _, stage := range []string{"async", "asyncHook4KiB", "middleware4"} {
		b.Run(stage, func(b *testing.B) {
			var (
				opts    RouteOptions
				n       = NewNode()
				done    = make(chan int32, 1)
				hook    = func(c Context) { done <- c.Seq() }
				handler = RouteHandler(func(Context) {})
				payload = buffer.NewBytes(make([]byte, 4096), true)
			)
			defer n.cancel()
			switch stage {
			case "async":
				handler = Handle(func(Context, NoRequest, NoResponse) {}, Async)
			case "asyncHook4KiB":
				hook = Handle(func(c Context, _ NoRequest, _ NoResponse) { done <- c.Seq() }, Async)
			case "middleware4":
				for range 4 {
					opts.Middlewares = append(opts.Middlewares, func(m *Middleware, c Context) { m.Next(c) })
				}
			}
			n.router.SetPostRouteHandler(hook)
			n.router.AddRouteHandler(1, handler, opts)
			setWorking(n)
			b.ReportAllocs()
			for b.Loop() {
				req := n.reqPool.Get().(*request)
				req.route, req.seq, req.message = 1, 7, payload
				n.router.handle(req)
				if <-done != 7 {
					b.Fatal("wrong sequence")
				}
			}
		})
	}
}

func (c *handlerBenchContext) Response(v any) error {
	buf, err := c.Proxy().PackMessage(&cluster.Message{Route: c.Route(), Seq: c.Seq(), Data: v})
	if err == nil {
		buf.Release()
	}
	return err
}

func BenchmarkRouteHandler(b *testing.B) {
	b.Run("ProtoInt", func(b *testing.B) {
		benchmarkRouteHandler(b, proto.DefaultCodec, wrapperspb.Int64(42), func(_ Context, req *wrapperspb.Int64Value, res *wrapperspb.Int64Value) {
			res.Value = req.Value + 1
		})
	})
	b.Run("ProtoBytes1K", func(b *testing.B) {
		benchmarkRouteHandler(b, proto.DefaultCodec, wrapperspb.Bytes(make([]byte, 1024)), func(_ Context, req *wrapperspb.BytesValue, res *wrapperspb.BytesValue) {
			res.Value = req.Value
		})
	})
	b.Run("JSON", func(b *testing.B) {
		benchmarkRouteHandler(b, json.DefaultCodec, &handlerInput{ID: 42}, func(_ Context, req *handlerInput, res *handlerOutput) {
			res.Code = req.ID
		})
	})
}

func benchmarkRouteHandler[Req, Res any](b *testing.B, codec encoding.Codec, input *Req, fn func(Context, *Req, *Res)) {
	var (
		n        = NewNode(WithCodec(codec))
		raw, err = codec.Marshal(input)
		ctx      = &handlerBenchContext{request: &request{node: n, ctx: b.Context(), message: raw, gid: "gate", route: 1, seq: 1}}
		fail     = WithHandlerError(func(_ Context, stage HandlerErrorStage, err error) { b.Fatal(stage, err) })
		legacy   = func(ctx Context) {
			var (
				req = new(Req)
				res = new(Res)
			)
			if err := ctx.Parse(req); err != nil {
				b.Fatal(err)
			}
			fn(ctx, req, res)
			if err := ctx.Response(res); err != nil {
				b.Fatal(err)
			}
		}
	)
	defer n.cancel()
	if err != nil {
		b.Fatal(err)
	}
	for _, tt := range []struct {
		name    string
		handler RouteHandler
	}{
		{"Legacy", legacy},
		{"Handle", Handle(fn, fail)},
		{"NoPool", Handle(fn, NoPool, fail)},
	} {
		b.Run(tt.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				safeCallContextHandler(tt.handler, ctx)
			}
		})
	}
}
