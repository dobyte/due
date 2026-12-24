package grpc_test

import (
	"context"
	"testing"
	"time"

	due "github.com/dobyte/due/transport/grpc/v2"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	pb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

// Each Next call acknowledges that the preceding event has been processed.
type controlledWatcher struct {
	*mockWatcher
	waiting chan struct{}
	events  chan []*registry.ServiceInstance
}

func (w *controlledWatcher) Next() ([]*registry.ServiceInstance, error) {
	select {
	case w.waiting <- struct{}{}:
	case <-w.ch:
		return nil, errors.ErrWatcherStopped
	}
	select {
	case rows := <-w.events:
		return rows, nil
	case <-w.ch:
		return nil, errors.ErrWatcherStopped
	}
}

func TestClientEmptySnapshotWait(t *testing.T) {
	s, _ := healthServer(t, health.NewServer())
	for _, mode := range []due.Dispatch{due.RoundRobin, due.WeightedRoundRobin, due.Random, due.ConsistentHash} {
		t.Run(string(mode), func(t *testing.T) {
			var (
				w    = &controlledWatcher{mockWatcher: newMockWatcher(), waiting: make(chan struct{}), events: make(chan []*registry.ServiceInstance, 1)}
				rows = []*registry.ServiceInstance{{ID: "one", State: "work", Services: []string{"health"}, Endpoint: "grpc://" + s.Addr()}}
				d    = &callbackDiscovery{
					watch: func(context.Context) (registry.Watcher, error) { return w, nil },
					list:  func() ([]*registry.ServiceInstance, error) { return rows, nil },
				}
				tr = due.NewTransporter(
					due.WithClientDiscovery(d),
					due.WithClientDispatch(mode),
					due.WithClientEmptySnapshotWait(time.Second),
					due.WithClientConcurrencyLimit(1),
				)
				service  = connection(t, tr, "discovery://health")
				instance = connection(t, tr, "direct://one")
				done     = make(chan error, 1)
			)
			defer tr.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ack := func() {
				t.Helper()
				select {
				case <-w.waiting:
				case <-ctx.Done():
					t.Fatal("watch did not advance")
				}
			}
			publish := func(snapshot []*registry.ServiceInstance) {
				t.Helper()
				w.events <- snapshot
				ack()
			}
			check := func(cc *grpc.ClientConn, want codes.Code, opts ...grpc.CallOption) {
				t.Helper()
				call, stop := context.WithTimeout(ctx, 150*time.Millisecond)
				defer stop()
				_, err := pb.NewHealthClient(cc).Check(call, &pb.HealthCheckRequest{}, opts...)
				if status.Code(err) != want {
					t.Fatalf("%s: want %s, got %v", cc.Target(), want, err)
				}
			}
			ack()
			publish(rows)
			for _, cc := range []*grpc.ClientConn{service, instance} {
				if err := checkHealth(t, cc); err != nil {
					t.Fatal(err)
				}
			}
			publish(nil)
			check(instance, codes.DeadlineExceeded)
			check(service, codes.Unavailable, grpc.WaitForReady(false))
			go func() {
				_, err := pb.NewHealthClient(service).Check(ctx, &pb.HealthCheckRequest{})
				done <- err
			}()
			select {
			case err := <-done:
				t.Fatalf("call returned before recovery: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			// Waiting for a route must not occupy the transporter's only slot.
			check(instance, codes.Unavailable, grpc.WaitForReady(false))
			publish(rows)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			publish([]*registry.ServiceInstance{{ID: "other", State: "work", Services: []string{"other"}, Endpoint: rows[0].Endpoint}})
			check(service, codes.Unavailable)
			check(instance, codes.Unavailable)
			if mode == due.WeightedRoundRobin {
				publish(rows)
				if err := checkHealth(t, service); err != nil {
					t.Fatal(err)
				}
				publish(nil)
				// A permanent withdrawal must eventually fail fast again.
				_, err := pb.NewHealthClient(service).Check(ctx, &pb.HealthCheckRequest{})
				if status.Code(err) != codes.Unavailable {
					t.Fatalf("expired window: %v", err)
				}
				publish(nil)
				check(service, codes.Unavailable)
				check(service, codes.DeadlineExceeded, grpc.WaitForReady(true))
			}
		})
	}
}

type blockingCheck struct {
	*health.Server
	entered chan struct{}
	release chan struct{}
}

func (h *blockingCheck) Check(ctx context.Context, req *pb.HealthCheckRequest) (*pb.HealthCheckResponse, error) {
	if req.Service == "block" {
		close(h.entered)
		select {
		case <-h.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &pb.HealthCheckResponse{}, nil
}

func TestClientConcurrencyAcrossConnections(t *testing.T) {
	h := &blockingCheck{Server: health.NewServer(), entered: make(chan struct{}), release: make(chan struct{})}
	a, tr := healthServer(t, h, due.WithClientConcurrencyLimit(1), due.WithClientQueueTimeout(100*time.Millisecond))
	b, _ := healthServer(t, health.NewServer())
	var (
		first = connection(t, tr, "direct://"+a.Addr())
		done  = make(chan error, 1)
	)
	second, err := tr.NewClient("direct://" + b.Addr())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		_, err := pb.NewHealthClient(first).Check(ctx, &pb.HealthCheckRequest{Service: "block"})
		done <- err
	}()
	select {
	case <-h.entered:
	case err := <-done:
		t.Fatalf("first RPC returned early: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	call := func() error {
		return second.Call(ctx, pb.Health_ServiceDesc.ServiceName, "Check", &pb.HealthCheckRequest{}, &pb.HealthCheckResponse{})
	}
	if err := call(); status.Code(err) != codes.DeadlineExceeded || ctx.Err() != nil {
		t.Fatalf("queue timeout: %v, context: %v", err, ctx.Err())
	}
	stream, err := pb.NewHealthClient(first).Watch(ctx, &pb.HealthCheckRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stream.Recv(); err != nil {
		t.Fatal(err)
	}
	close(h.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := call(); err != nil {
		t.Fatal(err)
	}
}
