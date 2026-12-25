package node

import (
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/encoding"
	"github.com/dobyte/due/v2/encoding/json"
	"github.com/dobyte/due/v2/encoding/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// Exercise the normal codec and packet writer without a live gateway.
type handlerBenchContext struct {
	*request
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
