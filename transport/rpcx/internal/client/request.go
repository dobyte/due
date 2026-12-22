package client

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"

	"github.com/dobyte/due/v2/core/def"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/codec"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
)

type encodedRequest struct {
	ctx     context.Context
	data    []byte
	hashKey string
}

// Each attempt gets a private copy for its before-encode plugins.
func (r *encodedRequest) MarshalMsg(dst []byte) ([]byte, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if len(dst) == 0 {
		// ClientBeforeEncode plugins may edit Payload in place. Never expose
		// the backing array shared by retries and hedged calls.
		return slices.Clone(r.data), nil
	}
	return append(dst, r.data...), nil
}

// Limit user codec and before-encode work even if a callback blocks past
// cancellation. Workers own their buffers and can never write a socket.
func (b *Builder) runEncoder(ctx context.Context, work func() error) error {
	select {
	case b.encoders <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	done := make(chan error, 1)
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
}

func (b *Builder) encode(ctx context.Context, args any) (any, error) {
	if b.dialOpts.SerializeType != protocol.MsgPack {
		return args, nil
	}
	var (
		req     = &encodedRequest{ctx: ctx}
		encoder = share.Codecs[protocol.MsgPack]
	)
	switch encoder.(type) {
	case codec.MsgpackCodec, *codec.MsgpackCodec:
	default:
		return args, nil
	}
	err := b.runEncoder(ctx, func() error {
		if b.opts.Dispatch == def.ConsistentHash {
			req.hashKey = fmt.Sprint(args)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		var err error
		req.data, err = encoder.Encode(args)
		return err
	})
	if err != nil {
		return nil, err
	}
	return req, nil
}

func (i *invocation) prepare(ctx context.Context, seq uint64) (*protocol.Message, error) {
	var (
		b   = i.client.builder
		msg = protocol.NewMessage()
	)
	meta, _ := ctx.Value(share.ReqMetaDataKey).(map[string]string)
	msg.Metadata = maps.Clone(meta)
	if msg.Metadata == nil {
		msg.Metadata = make(map[string]string)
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
	err := b.runEncoder(ctx, func() error {
		encoder := share.Codecs[msg.SerializeType()]
		if encoder == nil {
			return cli.ErrUnsupportedCodec
		}
		data, err := encoder.Encode(i.args)
		if err != nil {
			return err
		}
		msg.Payload = data
		if len(data) > 1024 {
			msg.SetCompressType(b.dialOpts.CompressType)
		}
		refreshTimeout(ctx, msg)
		return i.plugins.DoClientBeforeEncode(msg)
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
