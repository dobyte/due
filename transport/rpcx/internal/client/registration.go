package client

import (
	"context"

	"github.com/smallnest/rpcx/protocol"
)

// RPCX v1.9.4 can complete the same Call from both send and input on
// disconnect. Keep its wire format and codecs, but give the response, write
// failure, cancellation and disconnect a single point of ownership.
type pendingCall struct {
	reply any
	done  chan response
}

type response struct {
	metadata map[string]string
	err      error
}

func (p *peer) take(seq uint64) *pendingCall {
	value, _ := p.pending.LoadAndDelete(seq)
	call, _ := value.(*pendingCall)
	return call
}

func (p *peer) exchange(ctx context.Context, msg *protocol.Message, reply any) response {
	var (
		call *pendingCall
		seq  = msg.Seq()
	)
	if reply != nil {
		call = &pendingCall{reply: reply, done: make(chan response, 1)}
		p.pending.Store(seq, call)
	}
	if err := p.write(ctx, msg); err != nil {
		if call == nil || p.take(seq) != nil {
			return response{err: err}
		}
		// The reader already claimed this request. Preserve its response.
	}
	if call == nil {
		return response{}
	}
	select {
	case r := <-call.done:
		return r
	case <-ctx.Done():
		p.take(seq)
		return response{err: ctx.Err()}
	}
}
