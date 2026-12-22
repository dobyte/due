package client

import (
	"context"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/utils/xuuid"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
)

type guardedCall struct{}

// rpcx v1.9.4 starts send in a goroutine. Until send assigns the sequence,
// Client.call would cancel pending[0], potentially a different RPC. Delay
// cancellation for each SDK attempt until the before-encode hook, which
// runs after the sequence assignment. All Due attempts use Client.Call.
type registrationGuard struct {
	key     string
	mu      sync.Mutex
	next    uint64
	pending map[string]*attempt
}

var (
	_ cli.PreCallPlugin            = (*registrationGuard)(nil)
	_ cli.ClientBeforeEncodePlugin = (*registrationGuard)(nil)
	_ cli.PostCallPlugin           = (*registrationGuard)(nil)
)

// A per-pool key avoids reserving a public metadata name and keeps native
// calls on the same client from matching another call's attempt number.
func newRegistrationGuard() *registrationGuard {
	return &registrationGuard{
		key:     "due-internal-" + xuuid.UUID(),
		pending: make(map[string]*attempt),
	}
}

type attempt struct {
	context.Context
	id   string
	done chan struct{}
	stop func() bool
}

func (a *attempt) Done() <-chan struct{} { return a.done }

func (a *attempt) Err() error {
	select {
	case <-a.done:
		return a.Context.Err()
	default:
		return nil
	}
}

func (g *registrationGuard) PreCall(ctx context.Context, _, _ string, _ any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if ctx.Value(guardedCall{}) != true {
		return nil
	}
	shared, ok := ctx.(*share.Context)
	if !ok {
		return errors.New("rpcx: missing per-attempt context")
	}
	meta, _ := ctx.Value(share.ReqMetaDataKey).(map[string]string)
	g.mu.Lock()
	g.next++
	a := &attempt{Context: shared.Context, id: strconv.FormatUint(g.next, 10), done: make(chan struct{})}
	g.pending[a.id] = a
	g.mu.Unlock()

	// RPCX copies this map into the request before dispatch. Do not modify
	// the caller's metadata or expose the local correlation key on the wire.
	local := make(map[string]string, len(meta)+1)
	maps.Copy(local, meta)
	local[g.key] = a.id
	shared.SetValue(share.ReqMetaDataKey, local)
	shared.Context = a
	return nil
}

func (g *registrationGuard) ClientBeforeEncode(msg *protocol.Message) error {
	id, ok := msg.Metadata[g.key]
	if !ok {
		return nil
	}
	delete(msg.Metadata, g.key)
	g.mu.Lock()
	if a := g.pending[id]; a != nil && a.stop == nil {
		if deadline, ok := a.Deadline(); ok {
			msg.Metadata[share.ServerTimeout] = strconv.FormatInt(max(0, time.Until(deadline).Milliseconds()), 10)
		} else {
			delete(msg.Metadata, share.ServerTimeout)
		}
		a.stop = context.AfterFunc(a.Context, func() { close(a.done) })
	}
	g.mu.Unlock()
	return nil
}

func (g *registrationGuard) PostCall(ctx context.Context, _, _ string, _, _ any, _ error) error {
	// A local encode error or a closed connection may skip ClientBeforeEncode.
	if shared, ok := ctx.(*share.Context); ok {
		if a, ok := shared.Context.(*attempt); ok {
			g.mu.Lock()
			delete(g.pending, a.id)
			if a.stop != nil {
				a.stop()
			}
			g.mu.Unlock()
		}
	}
	return nil
}
