package grpc_test

import (
	"context"
	"testing"
	"time"

	grpc "github.com/dobyte/due/transport/grpc/v2"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/transport"
	grpcapi "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	pb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
)

func healthServer(t *testing.T, provider pb.HealthServer, opts ...grpc.Option) (transport.Server, *grpc.Transporter) {
	t.Helper()
	tr := grpc.NewTransporter(append(opts, grpc.WithServerAddr("127.0.0.1:0"))...)
	s, err := tr.NewServer()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterService(&pb.Health_ServiceDesc, provider); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Start() }()
	t.Cleanup(func() {
		if err := tr.Close(); err != nil {
			t.Error(err)
		}
		_ = s.Stop()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(3 * time.Second):
			t.Error("server did not exit")
		}
	})
	return s, tr
}

func connection(t *testing.T, tr *grpc.Transporter, target string) *grpcapi.ClientConn {
	t.Helper()
	c, err := tr.NewClient(target)
	if err != nil {
		t.Fatal(err)
	}
	return c.Client().(*grpcapi.ClientConn)
}

func checkHealth(t *testing.T, cc *grpcapi.ClientConn) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	_, err := pb.NewHealthClient(cc).Check(ctx, &pb.HealthCheckRequest{}, grpcapi.WaitForReady(true))
	return err
}

type panicHealth struct{ pb.UnimplementedHealthServer }

func (*panicHealth) Check(context.Context, *pb.HealthCheckRequest) (*pb.HealthCheckResponse, error) {
	panic("unary handler")
}
func (*panicHealth) Watch(*pb.HealthCheckRequest, grpcapi.ServerStreamingServer[pb.HealthCheckResponse]) error {
	panic("stream handler")
}

func TestServerRecovery(t *testing.T) {
	for _, outer := range []bool{false, true} {
		var opts []grpc.Option
		if outer {
			opts = append(opts, grpc.WithServerOptions(grpcapi.UnaryInterceptor(func(context.Context, any, *grpcapi.UnaryServerInfo, grpcapi.UnaryHandler) (any, error) {
				panic("outer interceptor")
			})))
		}
		s, tr := healthServer(t, new(panicHealth), opts...)
		cc := connection(t, tr, "direct://"+s.Addr())
		if err := checkHealth(t, cc); status.Code(err) != codes.Internal {
			t.Fatalf("outer=%t: %v", outer, err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		stream, err := pb.NewHealthClient(cc).Watch(ctx, &pb.HealthCheckRequest{})
		if err == nil {
			_, err = stream.Recv()
		}
		cancel()
		if status.Code(err) != codes.Internal {
			t.Fatalf("stream: %v", err)
		}
	}
}

func TestServerRegistration(t *testing.T) {
	tr := grpc.NewTransporter(grpc.WithServerAddr("127.0.0.1:0"))
	defer tr.Close()
	s, err := tr.NewServer()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	h := health.NewServer()
	for _, tt := range []struct{ desc, provider any }{
		{(*grpcapi.ServiceDesc)(nil), h},
		{grpcapi.ServiceDesc{ServiceName: "broken", HandlerType: 42}, h},
		{grpcapi.ServiceDesc{ServiceName: "broken", HandlerType: (*int)(nil)}, h},
		{&pb.Health_ServiceDesc, struct{}{}},
		{&pb.Health_ServiceDesc, (*health.Server)(nil)},
	} {
		if err := s.RegisterService(tt.desc, tt.provider); !errors.Is(err, errors.ErrInvalidServiceDesc) {
			t.Fatalf("invalid registration: %v", err)
		}
	}
	if err := s.RegisterService(pb.Health_ServiceDesc, h); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterService(&pb.Health_ServiceDesc, h); !errors.Is(err, errors.ErrServiceRegisterFailed) {
		t.Fatalf("duplicate: %v", err)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterService(&pb.Health_ServiceDesc, h); !errors.Is(err, errors.ErrServerClosed) {
		t.Fatalf("after stop: %v", err)
	}
}

func TestServerDrainTimeout(t *testing.T) {
	s, tr := healthServer(t, health.NewServer(), grpc.WithServerShutdownTimeout(50*time.Millisecond))
	cc := connection(t, tr, "direct://"+s.Addr())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stream, err := pb.NewHealthClient(cc).Watch(ctx, &pb.HealthCheckRequest{}, grpcapi.WaitForReady(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stream.Recv(); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterService(&pb.Health_ServiceDesc, health.NewServer()); !errors.Is(err, errors.ErrServerStarted) {
		t.Fatalf("late registration: %v", err)
	}
	start := time.Now()
	for range 2 {
		if err := s.Stop(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("forced stop: %v", err)
		}
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("drain took %s", elapsed)
	}
	if _, err := stream.Recv(); err == nil || ctx.Err() != nil {
		t.Fatalf("stream not interrupted: %v", err)
	}
}

type delayedHealth struct {
	pb.UnimplementedHealthServer
	entered chan struct{}
	release chan struct{}
}

func (h *delayedHealth) Check(context.Context, *pb.HealthCheckRequest) (*pb.HealthCheckResponse, error) {
	close(h.entered)
	<-h.release
	return &pb.HealthCheckResponse{}, nil
}

func TestForcedStopDoesNotWaitForUncooperativeHandler(t *testing.T) {
	h := &delayedHealth{entered: make(chan struct{}), release: make(chan struct{})}
	s, tr := healthServer(t, h, grpc.WithServerOptions(grpcapi.WaitForHandlers(true)), grpc.WithServerShutdownTimeout(50*time.Millisecond))
	defer close(h.release)
	cc := connection(t, tr, "direct://"+s.Addr())
	call := make(chan error, 1)
	go func() { call <- checkHealth(t, cc) }()
	select {
	case <-h.entered:
	case err := <-call:
		t.Fatalf("call ended before handler: %v", err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop() }()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("forced stop still waiting on application code")
	}
	if err := <-call; err == nil {
		t.Fatal("forced call succeeded")
	}
}
