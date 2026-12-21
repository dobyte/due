package client

import (
	"context"
	"maps"
	"testing"
	"testing/synctest"

	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
)

func TestCancellationWaitsForSequenceRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			guard  = newRegistrationGuard()
			meta   = map[string]string{"trace": "ok"}
			parent = context.WithValue(t.Context(), share.ReqMetaDataKey, meta)
		)
		ctx, cancel := context.WithCancel(context.WithValue(parent, guardedCall{}, true))
		defer cancel()
		shared := share.NewContext(ctx)
		if err := guard.PreCall(shared, "svc", "method", nil); err != nil {
			t.Fatal(err)
		}
		cancel()
		synctest.Wait()
		select {
		case <-shared.Done():
			t.Fatal("SDK saw cancellation before registering a sequence")
		default:
		}
		msg := protocol.NewMessage()
		msg.Metadata = maps.Clone(shared.Value(share.ReqMetaDataKey).(map[string]string))
		if err := guard.ClientBeforeEncode(msg); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if shared.Err() != context.Canceled || len(meta) != 1 || !maps.Equal(meta, msg.Metadata) {
			t.Fatalf("err=%v metadata=%v", shared.Err(), msg.Metadata)
		}
		if err := guard.PostCall(shared, "svc", "method", nil, nil, shared.Err()); err != nil || len(guard.pending) != 0 {
			t.Fatal("pending attempt after cancellation")
		}
	})
}

func TestRegistrationReleasedWhenEncodingFails(t *testing.T) {
	var (
		guard = newRegistrationGuard()
		ctx   = share.NewContext(context.WithValue(t.Context(), guardedCall{}, true))
	)
	if err := guard.PreCall(ctx, "svc", "method", nil); err != nil {
		t.Fatal(err)
	}
	if err := guard.PostCall(ctx, "svc", "method", nil, nil, cli.ErrUnsupportedCodec); err != nil || len(guard.pending) != 0 {
		t.Fatal("pending attempt after local failure")
	}
}
