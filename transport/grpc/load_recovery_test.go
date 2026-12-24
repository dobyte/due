//go:build integration

package grpc_test

import (
	"context"
	"testing"
	"time"

	due "github.com/dobyte/due/transport/grpc/v2"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	pb "google.golang.org/grpc/interop/grpc_testing"
	"google.golang.org/grpc/status"
)

func recoveryServers(t *testing.T) *due.Transporter {
	t.Helper()
	servers := due.NewTransporter(due.WithServerAddr("127.0.0.1:0"))
	t.Cleanup(func() {
		if err := servers.Close(); err != nil {
			t.Error(err)
		}
	})
	return servers
}

func TestUnaryDiscoveryRecovery(t *testing.T) {
	var (
		began       time.Time
		wait        func(<-chan struct{})
		check       func(string)
		attempts    int
		servers     = recoveryServers(t)
		initial     = newMockWatcher()
		retry       = make(chan struct{})
		resume      = make(chan struct{})
		replacement = &controlledWatcher{mockWatcher: newMockWatcher(), waiting: make(chan struct{}), events: make(chan []*registry.ServiceInstance, 1)}
		old         = startEchoNode(t, servers, 0)
		next        = startEchoNode(t, servers, 1)
		restored    = []*registry.ServiceInstance{next}
		discovery   = &callbackDiscovery{
			watch: func(ctx context.Context) (registry.Watcher, error) {
				attempts++
				switch attempts {
				case 1:
					return initial, nil
				case 2:
					close(retry)
					select {
					case <-resume:
						return nil, context.DeadlineExceeded
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				default:
					return replacement, nil
				}
			},
			list: func() ([]*registry.ServiceInstance, error) {
				if attempts == 1 {
					return []*registry.ServiceInstance{old}, nil
				}
				return restored, nil
			},
		}
		tr = due.NewTransporter(due.WithClientDiscovery(discovery), due.WithClientDispatch(due.WeightedRoundRobin), due.WithClientDialOptions(grpc.WithNoProxy()))
	)
	t.Cleanup(func() {
		if err := tr.Close(); err != nil {
			t.Error(err)
		}
	})
	client, err := tr.NewClient("discovery://echo")
	if err != nil {
		t.Fatal(err)
	}
	wait = func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(8 * time.Second):
			t.Fatal("watcher did not advance")
		}
	}
	check = func(id string) {
		t.Helper()
		var reply pb.SimpleResponse
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if err := client.Call(ctx, pb.TestService_ServiceDesc.ServiceName, "UnaryCall", &pb.SimpleRequest{}, &reply, grpc.WaitForReady(true)); err != nil || reply.ServerId != id {
			t.Fatalf("expected node %q, got %q, error %v", id, reply.ServerId, err)
		}
	}
	check(old.ID)
	began = time.Now()
	close(initial.ch)
	wait(retry)
	check(old.ID)
	close(resume)
	wait(replacement.waiting)
	check(next.ID)
	t.Logf("same client reached replacement after %v", time.Since(began))

	// Confirm the initial snapshot before withdrawing every endpoint.
	replacement.events <- restored
	wait(replacement.waiting)
	replacement.events <- nil
	wait(replacement.waiting)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	err = client.Call(ctx, pb.TestService_ServiceDesc.ServiceName, "UnaryCall", &pb.SimpleRequest{}, &pb.SimpleResponse{})
	cancel()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("expected fail-fast Unavailable for an empty route, got %v", err)
	}
	// An explicit wait is still bounded by the caller's deadline.
	ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
	err = client.Call(ctx, pb.TestService_ServiceDesc.ServiceName, "UnaryCall", &pb.SimpleRequest{}, &pb.SimpleResponse{}, grpc.WaitForReady(true))
	cancel()
	if status.Code(err) != codes.DeadlineExceeded {
		t.Fatalf("expected deadline while waiting for a route, got %v", err)
	}
	replacement.events <- restored
	wait(replacement.waiting)
	check(next.ID)
}
