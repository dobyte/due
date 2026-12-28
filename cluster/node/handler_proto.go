package node

import (
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/encoding/proto"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Below this size the reflection and pool overhead can exceed the copy cost.
const minPooledProtoBytes = 512

// req is zeroed by withMessage. Keep the loan independent of the field:
// the handler can replace it, or use its contents in the automatic reply.
func runProtoHandler[Req, Res any](ctx Context, req *Req, res *Res, handler func(Context, *Req, *Res), onError HandlerErrorFunc) {
	if msg, field, data := singleBytesField(ctx, req); field != nil {
		var (
			loan = buffer.MallocBytes(len(data))
			dst  = loan.Bytes()
		)
		defer loan.Release()
		copy(dst, data)
		msg.Set(field, protoreflect.ValueOfBytes(dst[:len(dst):len(dst)]))
	} else if err := ctx.Parse(req); err != nil {
		onError(ctx, HandlerParseError, err)
		return
	}

	handler(ctx, req, res)
	if res != nil {
		if err := ctx.Response(res); err != nil {
			onError(ctx, HandlerResponseError, err)
		}
	}
}

// Only accept one complete nonempty bytes field with implicit presence.
// Leave decryption, custom contexts and codecs, unknown fields, duplicates,
// explicit defaults and malformed input to the normal parser.
func singleBytesField(ctx Context, req any) (protoreflect.Message, protoreflect.FieldDescriptor, []byte) {
	r, ok := ctx.(*request)
	if !ok || r.node == nil || r.node.opts.codec != proto.DefaultCodec || r.node.opts.encryptor != nil || r.plaintext != nil {
		return nil, nil, nil
	}
	var raw []byte
	switch m := r.message.(type) {
	case *buffer.Bytes:
		raw = m.Bytes()
	case []byte:
		raw = m
	default:
		return nil, nil, nil
	}

	if len(raw) < minPooledProtoBytes {
		return nil, nil, nil
	}
	num, kind, n := protowire.ConsumeTag(raw)
	if n < 0 || kind != protowire.BytesType {
		return nil, nil, nil
	}
	data, size := protowire.ConsumeBytes(raw[n:])
	if size != len(raw)-n || len(data) < minPooledProtoBytes || len(data) > maxPooledPayload {
		return nil, nil, nil
	}
	p, ok := req.(protoreflect.ProtoMessage)
	if !ok {
		return nil, nil, nil
	}
	var (
		msg   = p.ProtoReflect()
		desc  = msg.Descriptor()
		field = desc.Fields().ByNumber(num)
	)
	if desc.Syntax() != protoreflect.Proto3 || field == nil || field.Kind() != protoreflect.BytesKind || field.IsList() || field.HasPresence() {
		return nil, nil, nil
	}
	return msg, field, data
}
