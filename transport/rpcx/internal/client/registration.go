package client

import (
	"context"
	"sync"

	"github.com/smallnest/rpcx/protocol"
)

// RPCX v1.9.4 can complete the same Call from both send and input on
// disconnect. Keep its wire format and codecs, but give the response, write
// failure, cancellation and disconnect a single point of ownership.
type pendingCall struct {
	reply any
	done  chan response
}

var pendingCalls = sync.Pool{New: func() any {
	return &pendingCall{done: make(chan response, 1)}
}}

// Reuse only after receiving the sole completion or removing the request
// before a reader can claim it. A late decoder still owns its private call.
func (c *pendingCall) recycle() {
	c.reply = nil
	pendingCalls.Put(c)
}

type response struct {
	metadata map[string]string
	err      error
}

func (p *peer) take(seq uint64) *pendingCall {
	p.pendingMu.Lock()
	call := p.pending[seq]
	delete(p.pending, seq)
	p.pendingMu.Unlock()
	return call
}

func (p *peer) exchange(ctx context.Context, msg *protocol.Message, reply any) response {
	var (
		call *pendingCall
		seq  = msg.Seq()
	)
	if reply != nil {
		call = pendingCalls.Get().(*pendingCall)
		call.reply = reply
		p.pendingMu.Lock()
		if p.pending == nil {
			p.pending = make(map[uint64]*pendingCall)
		}
		p.pending[seq] = call
		p.pendingMu.Unlock()
	}
	if err := p.write(ctx, msg); err != nil {
		if call == nil {
			return response{err: err}
		}
		if p.take(seq) != nil {
			call.recycle()
			return response{err: err}
		}
		// The reader already claimed this request. Preserve its response.
	}
	if call == nil {
		return response{}
	}
	select {
	case r := <-call.done:
		call.recycle()
		return r
	case <-ctx.Done():
		if p.take(seq) != nil {
			call.recycle()
		}
		return response{err: ctx.Err()}
	}
}
