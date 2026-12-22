package client

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"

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

// RPCX calls MarshalMsg once per attempt, after assigning the sequence.
// An encode error removes that attempt without writing a frame.
func (r *encodedRequest) MarshalMsg(dst []byte) ([]byte, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if len(dst) == 0 {
		return r.data, nil
	}
	return append(dst, r.data...), nil
}

// Run user serialization before handing the request to RPCX. A canceled
// encoder may finish later, but owns no connection or reply. Bound the
// number of outstanding encoders even if a custom marshaler never returns.
func (b *Builder) encode(ctx context.Context, args any) (any, error) {
	// Only the SDK's standard MessagePack codec accepts the MarshalMsg
	// wrapper. Preserve native argument types for application overrides.
	if b.dialOpts.SerializeType != protocol.MsgPack {
		return args, nil
	}
	var (
		err     error
		req     *encodedRequest
		done    chan struct{}
		encoder = share.Codecs[protocol.MsgPack]
	)
	switch encoder.(type) {
	case codec.MsgpackCodec, *codec.MsgpackCodec:
	default:
		return args, nil
	}
	select {
	case b.encoders <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	req = &encodedRequest{ctx: ctx}
	done = make(chan struct{})
	go func() {
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("rpcx: encode request: %v", v)
			}
			<-b.encoders
			close(done)
		}()
		if ctx.Err() != nil {
			return
		}
		if b.opts.Dispatch == def.ConsistentHash {
			req.hashKey = fmt.Sprint(args)
			if ctx.Err() != nil {
				return
			}
		}
		req.data, err = encoder.Encode(args)
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-done:
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return req, err
	}
}

// RPCX invokes UnmarshalMsg on its connection reader. Recover at the
// callback boundary so a faulty decoder fails just this invocation.
type guardedReply struct {
	dst any
	err error
}

func (r *guardedReply) UnmarshalMsg(data []byte) ([]byte, error) {
	// v1.9.4 exits the shared read loop on codec errors. Report the error
	// to the waiting caller after the SDK signals completion instead.
	defer func() {
		if v := recover(); v != nil {
			r.err = fmt.Errorf("rpcx: decode response: %v", v)
		}
	}()
	r.err = (codec.MsgpackCodec{}).Decode(data, r.dst)
	return nil, nil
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
