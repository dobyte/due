package client

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/dobyte/due/v2/core/def"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/codec"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
	"github.com/tinylib/msgp/msgp"
	"github.com/vmihailenco/msgpack/v5"
)

// Match the RPCX payload compression threshold.
const compressionThreshold = 1024

type encodedRequest struct {
	ctx     context.Context
	data    []byte
	hashKey string
}

// Give each mutating attempt a private copy for plugins and compression.
func (r *encodedRequest) MarshalMsg(dst []byte) ([]byte, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if len(dst) == 0 {
		return slices.Clone(r.data), nil
	}
	return append(dst, r.data...), nil
}

var (
	encoderResults  = sync.Pool{New: func() any { return make(chan error, 1) }}
	requestMessages = sync.Pool{New: func() any { return protocol.NewMessage() }}
)

// Limit user codec and before-encode work even if a callback blocks past
// cancellation. Workers own their buffers and can never write a socket.
func (b *Builder) runEncoder(ctx context.Context, work func() error) error {
	select {
	case b.encoders <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	done := encoderResults.Get().(chan error)
	go func() {
		var err error
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("rpcx: encode request: %v", v)
			}
			<-b.encoders
			done <- err
		}()
		if err = ctx.Err(); err == nil {
			err = work()
		}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		// On cancellation the worker may still send. Only recycle a drained channel.
		encoderResults.Put(done)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
}

func defaultMsgpack(c codec.Codec) bool {
	switch enc := c.(type) {
	case codec.MsgpackCodec:
		return true
	case *codec.MsgpackCodec:
		return enc != nil
	}
	return false
}

// These exact types use msgpack's built-in cases, without calling user code.
// Keep large copies and all reflective/custom encoders cancellable.
func inlineArgument(args any) bool {
	switch v := args.(type) {
	case nil, bool, int, int64, uint, uint64, float32, float64:
		return true
	case string:
		return len(v) <= compressionThreshold
	case []byte:
		return len(v) <= compressionThreshold
	}
	return false
}

// Match rpcx's generated-code precedence. For ordinary values the same
// MessagePack library can reuse an encoder across independent calls.
func (r *encodedRequest) encode(args any, hash bool) (err error) {
	if hash {
		r.hashKey = fmt.Sprint(args)
		if err = r.ctx.Err(); err != nil {
			return err
		}
	}
	if m, ok := args.(msgp.Marshaler); ok {
		r.data, err = m.MarshalMsg(nil)
	} else {
		r.data, err = msgpack.Marshal(args)
	}
	return err
}

func (b *Builder) encode(ctx context.Context, args any) (any, error) {
	if b.dialOpts.SerializeType != protocol.MsgPack || !defaultMsgpack(share.Codecs[protocol.MsgPack]) {
		return args, nil
	}
	var (
		err  error
		req  = &encodedRequest{ctx: ctx}
		hash = b.opts.Dispatch == def.ConsistentHash
	)
	if inlineArgument(args) {
		select {
		case b.encoders <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		err = req.encode(args, hash)
		<-b.encoders
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	} else {
		err = b.runEncoder(ctx, func() error { return req.encode(args, hash) })
	}
	if err != nil {
		return nil, err
	}
	return req, nil
}

func (i *invocation) prepare(ctx context.Context, seq uint64) (*protocol.Message, error) {
	var (
		err error
		msg *protocol.Message
		b   = i.client.builder
	)
	if i.hooks.beforeEncode {
		// Plugins can retain the message, even beyond a canceled call.
		msg = protocol.NewMessage()
	} else {
		msg = requestMessages.Get().(*protocol.Message)
	}
	meta, _ := ctx.Value(requestKey()).(map[string]string)
	if len(meta) != 0 || i.hooks.beforeEncode {
		msg.Metadata = maps.Clone(meta)
		if msg.Metadata == nil {
			msg.Metadata = make(map[string]string)
		}
	}
	msg.ServicePath = i.service
	msg.ServiceMethod = i.method
	msg.SetSeq(seq)
	msg.SetOneway(i.replyType == nil)
	msg.SetSerializeType(b.dialOpts.SerializeType)
	if i.service == "" && i.method == "" {
		msg.SetHeartbeat(true)
		msg.SetSerializeType(protocol.MsgPack)
	}
	// The default encoder consumed the arguments once in Builder.encode.
	// A plugin or compressor may mutate its input. Keep their private
	// copy in the bounded worker below, so large copies stay cancellable.
	if req, ok := i.args.(*encodedRequest); ok && !i.hooks.beforeEncode {
		if len(req.data) <= compressionThreshold || b.dialOpts.CompressType == protocol.None {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			msg.Payload = req.data
			return msg, nil
		}
	}
	err = b.runEncoder(ctx, func() error {
		encoder := share.Codecs[msg.SerializeType()]
		if encoder == nil {
			return cli.ErrUnsupportedCodec
		}
		data, err := encoder.Encode(i.args)
		if err != nil {
			return err
		}
		msg.Payload = data
		if len(data) > compressionThreshold {
			msg.SetCompressType(b.dialOpts.CompressType)
		}
		if i.hooks.beforeEncode {
			refreshTimeout(ctx, msg)
			return i.plugins.DoClientBeforeEncode(msg)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Plugins may edit the payload and metadata, but sequence ownership and
	// whether to expect a response are properties of this invocation.
	msg.SetSeq(seq)
	msg.SetOneway(i.replyType == nil)
	return msg, nil
}

// RPCX seeds each OneClient's hash buckets from map iteration. Rendezvous
// hashing keeps the winner independent of pool position and endpoint order.
type hashSelector struct {
	discovery cli.ServiceDiscovery
	done      <-chan struct{}
}

func (s hashSelector) WrapSelect(_ cli.SelectFunc) cli.SelectFunc {
	return func(_ context.Context, service, method string, args any) string {
		select {
		case <-s.done:
			return ""
		default:
		}
		var (
			key    string
			winner string
			best   uint64
			prefix string
		)
		if req, ok := args.(*encodedRequest); ok {
			key = req.hashKey
		} else {
			key = fmt.Sprint(args)
		}
		prefix = fmt.Sprintf("/%s/%s/%x/", service, method, sha256.Sum256([]byte(key)))
		for _, pair := range s.discovery.GetServices() {
			var (
				digest = sha256.Sum256([]byte(prefix + pair.Key))
				score  = binary.BigEndian.Uint64(digest[:])
			)
			if winner == "" || score > best || score == best && pair.Key < winner {
				winner, best = pair.Key, score
			}
		}
		return winner
	}
}
