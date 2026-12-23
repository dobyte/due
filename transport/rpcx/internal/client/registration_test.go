package client

import (
	"context"
	"testing"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
)

func assertNoPending(t *testing.T, p *testPeer) {
	t.Helper()
	p.client.builder.peers.Range(func(_, value any) bool {
		peer := value.(*peer)
		peer.pendingMu.Lock()
		for key := range peer.pending {
			t.Errorf("retained request sequence %v", key)
		}
		peer.pendingMu.Unlock()
		return true
	})
}

func TestCancellationRemovesOnlyItsOwnSequence(t *testing.T) {
	var (
		reply int
		p     = newTestPeer(t, Options{FailMode: cli.Failfast})
		first = p.call(t.Context(), &reply)
		conn  = p.accept()
		msg   = p.read(conn)
	)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	second := p.call(ctx, new(int))
	other := p.read(conn)
	cancel()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	p.respond(conn, other, 9)
	p.respond(conn, msg, 42)
	if err := <-first; err != nil || reply != 42 {
		t.Fatal(reply, err)
	}
	assertNoPending(t, p)
}

type denyEncode struct{}

func (denyEncode) ClientBeforeEncode(*protocol.Message) error { return errors.ErrInvalidArgument }

func TestBeforeEncodeRejectionDoesNotSendOrRetry(t *testing.T) {
	for _, mode := range []cli.FailMode{cli.Failfast, cli.Failtry, cli.Failover, cli.Failbackup} {
		var (
			p       = newTestPeer(t, Options{FailMode: mode})
			plugins = p.client.cli.GetPlugins()
			hook    = denyEncode{}
		)
		plugins.Add(hook)
		if err := <-p.call(t.Context(), nil); !errors.Is(err, errors.ErrInvalidArgument) {
			t.Fatal(mode, err)
		}
		assertNoPending(t, p)
		plugins.Remove(hook)
		if err := p.client.Call(t.Context(), "Assets", "Next", 1, nil); err != nil {
			t.Fatal(err)
		}
		if m := p.read(p.accept()); m.ServiceMethod != "Next" || m.Seq() != 1 {
			t.Fatal(mode, m)
		}
	}
}
