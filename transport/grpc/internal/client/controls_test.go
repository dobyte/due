package client

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/status"
)

func TestLimiterQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lifetime, closeClient := context.WithCancel(t.Context())
		defer closeClient()
		var (
			calls int
			l     = &unaryLimiter{lifetime: lifetime, slots: make(chan struct{}, 1), timeout: time.Second}
			done  = make(chan error, 1)
			start = func(ctx context.Context) {
				go func() {
					done <- l.intercept(ctx, "", nil, nil, nil, func(call context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
						calls++
						if call != ctx {
							t.Error("replaced RPC context")
						}
						time.Sleep(2 * time.Second)
						return call.Err()
					})
				}()
				synctest.Wait()
			}
			check = func(want codes.Code) {
				t.Helper()
				if err := <-done; status.Code(err) != want {
					t.Fatalf("want %s, got %v", want, err)
				}
			}
		)
		l.slots <- struct{}{}
		start(t.Context())
		check(codes.DeadlineExceeded)
		ctx, cancel := context.WithCancel(t.Context())
		start(ctx)
		cancel()
		check(codes.Canceled)
		short, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
		start(short)
		check(codes.DeadlineExceeded)
		stop()
		start(t.Context())
		time.Sleep(500 * time.Millisecond)
		<-l.slots
		check(codes.OK)
		if calls != 1 || len(l.slots) != 0 {
			t.Fatalf("calls=%d slots=%d", calls, len(l.slots))
		}
		l.timeout = 0
		l.slots <- struct{}{}
		start(t.Context())
		closeClient()
		check(codes.Unavailable)
		<-l.slots
		start(t.Context())
		check(codes.Unavailable)
		if calls != 1 || len(l.slots) != 0 {
			t.Fatal("unexpected invocation or leaked slot after close")
		}
	})
}

func TestLimiterReleasesOnPanic(t *testing.T) {
	l := &unaryLimiter{lifetime: t.Context(), slots: make(chan struct{}, 1)}
	defer func() {
		if recover() != "test panic" || len(l.slots) != 0 {
			t.Fatal("lost panic or leaked slot")
		}
	}()
	_ = l.intercept(t.Context(), "", nil, nil, nil, func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
		panic("test panic")
	})
}

type observedState struct {
	resolver.ClientConn
	addresses int
}

func (s *observedState) UpdateState(state resolver.State) error {
	s.addresses = len(state.Addresses)
	return nil
}

func TestEmptySnapshotWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			empty atomic.Bool
			out   = &observedState{}
			r     = &recoveryResolver{empty: &empty, wait: time.Second}
			c     = &recoveryConn{ClientConn: out, owner: r}
			state = resolver.State{Addresses: []resolver.Address{{Addr: "localhost:1234"}}}
		)
		empty.Store(true)
		_ = c.UpdateState(resolver.State{})
		if c.until.Load() != nil {
			t.Fatal("initial empty list opened a window")
		}
		empty.Store(false)
		_ = c.UpdateState(state)
		_ = c.UpdateState(resolver.State{})
		if c.until.Load() != nil {
			t.Fatal("partial withdrawal opened a window")
		}
		_ = c.UpdateState(state)
		empty.Store(true)
		_ = c.UpdateState(resolver.State{})
		until := c.until.Load()
		if out.addresses != 0 || until == nil || time.Until(*until) != time.Second {
			t.Fatal("expected immediate withdrawal and one recovery window")
		}
		time.Sleep(time.Second)
		_ = c.UpdateState(resolver.State{})
		if c.until.Load() != until {
			t.Fatal("duplicate empty list extended window")
		}
		empty.Store(false)
		_ = c.UpdateState(state)
		if c.until.Load() != nil || out.addresses != 1 {
			t.Fatal("restored route did not close window")
		}
	})
}
