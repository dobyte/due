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

func TestGatePushAfterEndpointRemoval(t *testing.T) {
	for _, ack := range []bool{false, true} {
		t.Run(fmt.Sprintf("ack=%t", ack), func(t *testing.T) {
			var (
				calls    int
				opts     = baseLinkOptions()
				received = make(chan []byte, 2)
				provider = &gateProviderStub{pushFn: func(_ context.Context, _ cluster.Session, _ int64, _ bool, buf buffer.Buffer) error {
					received <- bytes.Clone(buf.Bytes())
					return nil
				}}
			)
			_, addr := startGateServer(t, provider)
			opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
				calls++
				return "new", nil
			}}
			linker := NewGateLinker(t.Context(), opts)
			defer linker.Close()
			linker.dispatcher.ReplaceServices(gateService("new", addr))
			linker.sources.Store(int64(1), "old")
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for range 2 {
				if err := linker.Push(ctx, &PushArgs{
					Kind: cluster.User, Target: 1, Ack: ack,
					Message: &Message{Route: 59, Data: []byte("payload")},
				}); err != nil {
					t.Fatal(err)
				}
				select {
				case data := <-received:
					if !bytes.HasSuffix(data, []byte("payload")) {
						t.Fatalf("damaged push: %x", data)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			if calls != 1 || provider.pushCount.Load() != 2 {
				t.Fatalf("lookups=%d pushes=%d", calls, provider.pushCount.Load())
			}
			if gid, _ := linker.sources.Load(int64(1)); gid != "new" {
				t.Fatalf("cached gate = %v", gid)
			}
		})
	}
}

func TestGateMissingEndpointRetryLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		gid       string
		lookupErr error
		want      error
	}{
		{"same gate", "old", nil, errors.ErrNotFoundEndpoint},
		{"another missing gate", "missing", nil, errors.ErrNotFoundEndpoint},
		{"offline", "", nil, errors.ErrNotFoundUserLocation},
		{"locator failure", "", context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				calls int
				opts  = baseLinkOptions()
			)
			opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
				calls++
				return tc.gid, tc.lookupErr
			}}
			linker := NewGateLinker(t.Context(), opts)
			defer linker.Close()
			for _, ack := range []bool{false, true} {
				calls = 0
				linker.sources.Store(int64(1), "old")
				payload := buffer.NewBytes([]byte("payload"))
				if ack {
					payload.Delay(2)
				}
				if err := linker.doPush(t.Context(), cluster.User, 1, false, payload, ack); !errors.Is(err, tc.want) {
					t.Fatalf("ack=%t error=%v want=%v", ack, err, tc.want)
				}
				if gid, ok := linker.sources.Load(int64(1)); ok || calls != 1 || payload.Len() != 0 {
					t.Fatalf("ack=%t cached=%v lookups=%d bytes=%d", ack, gid, calls, payload.Len())
				}
			}
		})
	}
}

func TestGateRebindDuringRelocation(t *testing.T) {
	var (
		linker   *GateLinker
		opts     = baseLinkOptions()
		provider = &gateProviderStub{}
	)
	_, addr := startGateServer(t, provider)
	opts.Locator = &locatorStub{locateGateFn: func(_ context.Context, uid int64) (string, error) {
		// A bind notification arrived while the old lookup was in flight.
		linker.sources.Store(uid, "new")
		return "old", nil
	}}
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.dispatcher.ReplaceServices(gateService("new", addr))
	linker.sources.Store(int64(1), "old")
	if ip, err := linker.GetIP(t.Context(), &GetIPArgs{Kind: cluster.User, Target: 1}); err != nil || ip != "127.0.0.1" {
		t.Fatalf("GetIP = %q, %v", ip, err)
	}
	if gid, _ := linker.sources.Load(int64(1)); gid != "new" {
		t.Fatalf("cached gate = %v", gid)
	}
}

func TestGatePushRelocationBoundaries(t *testing.T) {
	var (
		calls    int
		opts     = baseLinkOptions()
		provider = &gateProviderStub{pushFn: func(_ context.Context, _ cluster.Session, uid int64, _ bool, _ buffer.Buffer) error {
			if uid == 1 {
				return errors.ErrNotFoundSession
			}
			return errors.ErrUnknownError
		}}
	)
	_, addr := startGateServer(t, provider)
	opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
		calls++
		return "new", nil
	}}
	linker := NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.dispatcher.ReplaceServices(gateService("new", addr))
	for _, tc := range []struct {
		name     string
		uid      int64
		cached   string
		explicit string
		wantErr  error
		lookups  int
		pushes   int64
	}{
		{"missing endpoint then missing session", 1, "old", "", errors.ErrNotFoundSession, 1, 1},
		{"unknown result", 2, "new", "", errors.ErrUnknownError, 0, 1},
		{"explicit gate", 3, "new", "old", errors.ErrNotFoundEndpoint, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			before := provider.pushCount.Load()
			linker.sources.Store(tc.uid, tc.cached)
			if err := linker.Push(t.Context(), &PushArgs{
				Kind: cluster.User, Target: tc.uid, GID: tc.explicit, Ack: true,
				Message: &Message{Route: 59, Data: []byte("payload")},
			}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Push error = %v, want %v", err, tc.wantErr)
			}
			if pushes := provider.pushCount.Load() - before; pushes != tc.pushes || calls != tc.lookups {
				t.Fatalf("lookups=%d pushes=%d", calls, pushes)
			}
		})
	}
}
