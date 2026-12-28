package node

import (
	"bytes"
	"strconv"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/encoding"
	"github.com/dobyte/due/v2/encoding/proto"
	pb "google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func BenchmarkHandlerProtoBytes(b *testing.B) {
	for _, size := range []int{64, 512, 1024, 4096} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			var (
				n        = NewNode(WithCodec(proto.DefaultCodec))
				raw, err = proto.Marshal(wrapperspb.Bytes(make([]byte, size)))
				ctx      = &request{node: n, message: buffer.NewBytes(raw, true), gid: "gate"}
				fn       = func(_ Context, req *wrapperspb.BytesValue, _ NoResponse) {
					if len(req.Value) != size {
						b.Fatal("invalid length")
					}
				}
			)
			defer n.cancel()
			if err != nil {
				b.Fatal(err)
			}
			for _, tc := range []struct {
				name string
				run  RouteHandler
			}{
				{"Default", Handle(fn)},
				{"Reuse", Handle(fn, ReuseProtoBytes)},
			} {
				b.Run(tc.name, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						tc.run(ctx)
					}
				})
			}
		})
	}
}

func TestHandleProtoBytesWire(t *testing.T) {
	var (
		n      = newTestNode(t, WithCodec(proto.DefaultCodec))
		encode = func(size int) []byte {
			raw, err := proto.Marshal(wrapperspb.Bytes(bytes.Repeat([]byte{42}, size)))
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		raw = encode(1025)
	)
	for _, tt := range []struct {
		name  string
		wire  []byte
		reuse bool
	}{
		{"empty", nil, false},
		{"emptyField", []byte{10, 0}, false},
		{"small", encode(minPooledProtoBytes - 1), false},
		{"minimum", encode(minPooledProtoBytes), true},
		{"maximum", encode(maxPooledPayload), true},
		{"large", encode(maxPooledPayload + 1), false},
		{"duplicate", append(bytes.Clone(raw), 10, 1, 9), false},
		{"unknown", append(bytes.Clone(raw), 16, 9), false},
		{"unknownOnly", append([]byte{18}, raw[1:]...), false},
		{"truncated", raw[:len(raw)-1], false},
		{"trailingGarbage", append(bytes.Clone(raw), 0), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				called, failed bool
				want           wrapperspb.BytesValue
				ctx            = &request{node: n, message: tt.wire}
				wantErr        = proto.Unmarshal(tt.wire, &want)
				_, field, _    = singleBytesField(ctx, &wrapperspb.BytesValue{})
			)
			if (field != nil) != tt.reuse {
				t.Fatal("unexpected decoder selection")
			}
			Handle(func(_ Context, req *wrapperspb.BytesValue, res NoResponse) {
				called = true
				if res != nil || !pb.Equal(req, &want) {
					t.Fatal("decoded message differs from protobuf")
				}
			}, ReuseProtoBytes, WithHandlerError(func(_ Context, stage HandlerErrorStage, err error) {
				failed = true
				if stage != HandlerParseError || err == nil {
					t.Fatal("unexpected error", stage, err)
				}
			}))(ctx)
			if failed != (wantErr != nil) || called == failed {
				t.Fatal("unexpected handler outcome")
			}
		})
	}
}

func TestHandleProtoBytesIsolation(t *testing.T) {
	var (
		wg       sync.WaitGroup
		n        = newTestNode(t, WithCodec(proto.DefaultCodec))
		raw, err = proto.Marshal(&anypb.Any{Value: bytes.Repeat([]byte{7}, 1025)})
		input    = buffer.NewBytes(raw, true)
		fn       = Handle(func(c Context, req *anypb.Any, _ NoResponse) {
			if len(req.Value) != 1025 || cap(req.Value) != 1025 || req.Value[0] != 7 {
				t.Error("invalid scratch slice")
				return
			}
			req.Value[0] = 9
			var other anypb.Any
			if err := c.Parse(&other); err != nil || other.Value[0] != 7 {
				t.Error("request mutation reached the original message")
			}
			req.Value = other.Value
		}, ReuseProtoBytes)
	)
	if err != nil {
		t.Fatal(err)
	}
	for range 8 {
		wg.Go(func() {
			ctx := &request{node: n, message: input}
			for range 100 {
				fn(ctx)
			}
		})
	}
	wg.Wait()
}

type parseOverride struct{ *request }

func (c *parseOverride) Parse(any) error { return errStub }

type protoOverride struct{ encoding.Codec }

func (protoOverride) Unmarshal([]byte, any) error { return errStub }

func TestHandleProtoBytesFallback(t *testing.T) {
	var (
		retained  *wrapperspb.BytesValue
		n         = newTestNode(t, WithCodec(proto.DefaultCodec))
		raw, err  = proto.Marshal(wrapperspb.Bytes(bytes.Repeat([]byte{7}, 1025)))
		ctx       = &request{node: n, message: raw, gid: "gate"}
		custom    = &request{node: newTestNode(t, WithCodec(protoOverride{proto.DefaultCodec})), message: raw}
		encrypted = &request{node: newTestNode(t, WithCodec(proto.DefaultCodec), WithEncryptor(&stubEncryptor{decryptErr: errStub})), message: raw, gid: "gate"}
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []Context{&parseOverride{ctx}, encrypted, custom} {
		reported := false
		Handle(func(Context, *wrapperspb.BytesValue, NoResponse) { t.Fatal("expected parse failure") }, ReuseProtoBytes, WithHandlerError(func(_ Context, stage HandlerErrorStage, err error) {
			reported = stage == HandlerParseError && err == errStub
		}))(c)
		if !reported {
			t.Fatal("parse error not preserved")
		}
	}
	Handle(func(_ Context, req *wrapperspb.BytesValue, _ NoResponse) { retained = req }, ReuseProtoBytes|NoPool)(ctx)
	clear(raw)
	if retained == nil || len(retained.Value) != 1025 || retained.Value[0] != 7 {
		t.Fatal("NoPool did not preserve independent request")
	}
}

func TestHandleProtoBytesPanic(t *testing.T) {
	var (
		calls    int
		n        = newTestNode(t, WithCodec(proto.DefaultCodec))
		raw, err = proto.Marshal(wrapperspb.Bytes(make([]byte, 1024)))
		ctx      = &request{node: n, message: raw}
		fn       = Handle(func(_ Context, req *wrapperspb.BytesValue, _ NoResponse) {
			calls++
			if calls == 1 {
				req.Value[0] = 9
				panic(errStub)
			}
			if req.Value != nil {
				t.Fatal("stale bytes on empty input")
			}
		}, ReuseProtoBytes)
	)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() != errStub {
				t.Fatal("panic did not propagate")
			}
		}()
		fn(ctx)
	}()
	ctx.message = []byte{}
	fn(ctx)
	if calls != 2 {
		t.Fatal("handler did not run twice")
	}
}

func TestHandleProtoBytesActorReply(t *testing.T) {
	var (
		n     = newTestNode(t, WithCodec(proto.DefaultCodec))
		data  = bytes.Repeat([]byte{5}, 4096)
		reply = make(chan []byte, 1)
	)
	n.router.AddRouteHandler(actorReplyRoute, Handle(func(_ Context, req, res *wrapperspb.BytesValue) {
		res.Value = req.Value
		req.Value = nil
	}, Async|ReuseProtoBytes))
	setWorking(n)
	actor := newActorReplyRegressionActor(t, n, "bytes", map[int32]RouteHandler{
		actorReplyRoute: Handle(func(_ Context, req *wrapperspb.BytesValue, _ NoResponse) {
			reply <- bytes.Clone(req.Value)
		}, ReuseProtoBytes),
	})
	if err := actor.Push(actorReplyUID, &cluster.Message{Route: actorReplyRoute, Seq: actorReplySeq, Data: wrapperspb.Bytes(data)}); err != nil {
		t.Fatal(err)
	}
	n.router.handle(waitActorReplyRegression(t, n.router.receive()))
	if got := waitActorReplyRegression(t, reply); !bytes.Equal(got, data) {
		t.Fatal("unexpected reply")
	}
}
