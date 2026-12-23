package grpc_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	due "github.com/dobyte/due/transport/grpc/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	pb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/stats"
)

type rpcObserver struct {
	connections atomic.Int32
	calls       atomic.Int32
}

func (h *rpcObserver) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	h.connections.Add(1)
	return ctx
}
func (*rpcObserver) HandleConn(context.Context, stats.ConnStats) {}
func (h *rpcObserver) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	h.calls.Add(1)
	return ctx
}
func (*rpcObserver) HandleRPC(context.Context, stats.RPCStats) {}

func TestServerPreservesStatsHandler(t *testing.T) {
	for _, withCreds := range []bool{false, true} {
		var (
			observer = &rpcObserver{}
			opts     = []grpc.ServerOption{grpc.StatsHandler(observer)}
		)
		if withCreds {
			opts = append(opts, grpc.Creds(insecure.NewCredentials()))
		}
		s, tr := healthServer(t, health.NewServer(), due.WithServerOptions(opts...))
		if err := checkHealth(t, connection(t, tr, "direct://"+s.Addr())); err != nil {
			t.Fatal(err)
		}
		if observer.connections.Load() != 1 || observer.calls.Load() != 1 {
			t.Fatalf("unexpected callbacks with credentials=%v", withCreds)
		}
	}
}

// Include the responder and the HTTP/2 transport. Compare the same warm
// connection with and without a non-credential server option.
func BenchmarkUnary(b *testing.B) {
	for _, mode := range []string{"Default", "MessageLimit"} {
		b.Run(mode, func(b *testing.B) {
			var (
				tr    *due.Transporter
				req   = &pb.HealthCheckRequest{}
				reply = &pb.HealthCheckResponse{}
				done  = make(chan error, 1)
				opts  = []due.Option{due.WithServerAddr("127.0.0.1:0")}
			)
			if mode == "MessageLimit" {
				opts = append(opts, due.WithServerOptions(grpc.MaxRecvMsgSize(4<<20)))
			}
			tr = due.NewTransporter(opts...)
			s, err := tr.NewServer()
			if err != nil {
				b.Fatal(err)
			}
			if err := s.RegisterService(&pb.Health_ServiceDesc, health.NewServer()); err != nil {
				s.Stop()
				b.Fatal(err)
			}
			go func() { done <- s.Start() }()
			b.Cleanup(func() {
				tr.Close()
				s.Stop()
				if err := <-done; err != nil {
					b.Error(err)
				}
			})
			c, err := tr.NewClient("direct://" + s.Addr())
			if err != nil {
				b.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(b.Context(), 5*time.Second)
			defer cancel()
			if err := c.Call(ctx, "grpc.health.v1.Health", "Check", req, reply, grpc.WaitForReady(true)); err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				if err := c.Call(b.Context(), "grpc.health.v1.Health", "Check", req, reply); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Short-circuit before the network to isolate client lookup and method preparation.
func BenchmarkClientOverhead(b *testing.B) {
	const (
		target  = "direct://127.0.0.1:8011"
		service = "example.inventory.v1.InventoryService"
		method  = "GetUserInventory"
	)
	tr := due.NewTransporter(due.WithClientDialOptions(grpc.WithUnaryInterceptor(func(context.Context, string, any, any, *grpc.ClientConn, grpc.UnaryInvoker, ...grpc.CallOption) error {
		return nil
	})))
	b.Cleanup(func() { tr.Close() })
	c, err := tr.NewClient(target)
	if err != nil {
		b.Fatal(err)
	}
	for _, addr := range []string{target, target + "?version=1"} {
		if _, err := tr.NewClient(addr); err != nil {
			b.Fatal(err)
		}
		b.Run(addr, func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, err := tr.NewClient(addr); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
	b.Run("Call", func(b *testing.B) {
		for b.Loop() {
			if err := c.Call(b.Context(), service, method, nil, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("CallOption", func(b *testing.B) {
		for b.Loop() {
			if err := c.Call(b.Context(), service, method, nil, nil, grpc.WaitForReady(true)); err != nil {
				b.Fatal(err)
			}
		}
	})
}
