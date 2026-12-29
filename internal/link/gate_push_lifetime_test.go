package link

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
)

// TestGatePushAckRetryKeepsPayload checks the public UID push path across a gate relocation.
func TestGatePushAckRetryKeepsPayload(t *testing.T) {
	for _, tc := range []struct {
		name string
		data any
	}{
		{name: "raw", data: []byte("contest waiting result")},
		{name: "encoded", data: struct{ Result int }{Result: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) { testGatePushAckRetryKeepsPayload(t, tc.data) })
	}
}

func testGatePushAckRetryKeepsPayload(t *testing.T, data any) {
	var (
		linker  *GateLinker
		opts    = baseLinkOptions()
		first   = make(chan []byte, 1)
		second  = make(chan []byte, 1)
		oldGate = &gateProviderStub{pushFn: func(_ context.Context, _ cluster.Session, _ int64, _ bool, buf buffer.Buffer) error {
			first <- bytes.Clone(buf.Bytes())
			return errors.ErrNotFoundSession
		}}
		newGate = &gateProviderStub{pushFn: func(_ context.Context, _ cluster.Session, _ int64, _ bool, buf buffer.Buffer) error {
			second <- bytes.Clone(buf.Bytes())
			return nil
		}}
	)
	_, oldAddr := startGateServer(t, oldGate)
	_, newAddr := startGateServer(t, newGate)
	opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
		return "new-gate", nil
	}}
	linker = NewGateLinker(context.Background(), opts)
	t.Cleanup(func() { _ = linker.Close() })
	linker.dispatcher.ReplaceServices(gateService("old-gate", oldAddr), gateService("new-gate", newAddr))
	linker.sources.Store(int64(9788), "old-gate")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := linker.Push(ctx, &PushArgs{
		Kind: cluster.User, Target: 9788, Ack: true,
		Message: &Message{Route: 59, Data: data},
	}); err != nil {
		t.Fatalf("push after relocation: %v", err)
	}
	select {
	case received := <-second:
		expected := <-first
		if !bytes.Equal(received, expected) {
			t.Fatalf("retry payload changed: first=%x retry=%x", expected, received)
		}
	case <-ctx.Done():
		t.Fatal("new gate did not receive retry")
	}
}

// TestGatePushLookupFailureReleasesPayload covers failures before transport takes ownership.
func TestGatePushLookupFailureReleasesPayload(t *testing.T) {
	for _, ack := range []bool{false, true} {
		for _, buildFailure := range []bool{false, true} {
			t.Run(fmt.Sprintf("ack=%t/build=%t", ack, buildFailure), func(t *testing.T) {
				var (
					linker  *GateLinker
					opts    = baseLinkOptions()
					payload = buffer.NewBytes([]byte("payload"))
				)
				opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
					if buildFailure {
						return "missing-gate", nil
					}
					return "", errors.ErrNotFoundUserLocation
				}}
				linker = NewGateLinker(context.Background(), opts)
				t.Cleanup(func() { _ = linker.Close() })
				if ack {
					payload.Delay(2)
				}
				if err := linker.doPush(context.Background(), cluster.User, 9788, false, payload, ack); err == nil {
					t.Fatal("expected lookup/build error")
				}
				if payload.Len() != 0 {
					t.Fatalf("payload retained after failed push: %d bytes", payload.Len())
				}
			})
		}
	}
}

func TestGatePushAckUnchangedGate(t *testing.T) {
	var (
		linker   *GateLinker
		opts     = baseLinkOptions()
		msg      = &Message{Route: 59, Data: []byte("payload")}
		provider = &gateProviderStub{pushFn: func(
			_ context.Context, _ cluster.Session, uid int64, _ bool, _ buffer.Buffer,
		) error {
			if uid == 3 {
				return nil
			}
			return errors.ErrNotFoundSession
		}}
	)
	_, addr := startGateServer(t, provider)
	opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
		return "same-gate", nil
	}}
	linker = NewGateLinker(t.Context(), opts)
	t.Cleanup(func() { _ = linker.Close() })
	linker.dispatcher.ReplaceServices(gateService("same-gate", addr))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if err := linker.Push(ctx, &PushArgs{
		Kind: cluster.User, Target: 1, Message: msg, Ack: true,
	}); !errors.Is(err, errors.ErrNotFoundSession) {
		t.Errorf("Push error = %v, want ErrNotFoundSession", err)
	}
	if total, err := linker.Multicast(ctx, &MulticastArgs{
		Kind: cluster.User, Targets: []int64{1, 2}, Message: msg, Ack: true,
	}); total != 0 || !errors.Is(err, errors.ErrNotFoundSession) {
		t.Errorf("all missing: got (%d, %v), want (0, ErrNotFoundSession)", total, err)
	}
	if total, err := linker.Multicast(ctx, &MulticastArgs{
		Kind: cluster.User, Targets: []int64{1, 3}, Message: msg, Ack: true,
	}); total != 1 || err != nil {
		t.Errorf("partial delivery: got (%d, %v), want (1, nil)", total, err)
	}
}
