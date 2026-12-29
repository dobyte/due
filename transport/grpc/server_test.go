package grpc_test

import (
	"context"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	grpc "github.com/dobyte/due/transport/grpc/v2"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/transport"
	grpcapi "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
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
	var (
		h         = health.NewServer()
		method    = pb.Health_ServiceDesc.Methods[0]
		stream    = pb.Health_ServiceDesc.Streams[0]
		collision = stream
		unmarked  = stream
	)
	collision.StreamName = method.MethodName
	unmarked.ServerStreams, unmarked.ClientStreams = false, false
	for _, tt := range []struct{ desc, provider any }{
		{(*grpcapi.ServiceDesc)(nil), h},
		{&pb.Health_ServiceDesc, nil},
		{grpcapi.ServiceDesc{ServiceName: "dup", Methods: []grpcapi.MethodDesc{method, method}}, nil},
		{grpcapi.ServiceDesc{ServiceName: "dup", Streams: []grpcapi.StreamDesc{stream, stream}}, nil},
		{grpcapi.ServiceDesc{ServiceName: "collision", Methods: []grpcapi.MethodDesc{method}, Streams: []grpcapi.StreamDesc{collision}}, nil},
		{grpcapi.ServiceDesc{ServiceName: "unmarked", Streams: []grpcapi.StreamDesc{unmarked}}, nil},
		{grpcapi.ServiceDesc{ServiceName: "broken", HandlerType: 42}, h},
		{grpcapi.ServiceDesc{ServiceName: "broken", HandlerType: (*int)(nil)}, h},
		{&pb.Health_ServiceDesc, struct{}{}},
		{&pb.Health_ServiceDesc, (*health.Server)(nil)},
	} {
		if err := s.RegisterService(tt.desc, tt.provider); !errors.Is(err, errors.ErrInvalidServiceDesc) {
			t.Fatalf("invalid registration: %v", err)
		}
	}
	legacy := grpcapi.ServiceDesc{ServiceName: "legacy", Methods: []grpcapi.MethodDesc{{
		MethodName: "Check", Handler: func(any, context.Context, func(any) error, grpcapi.UnaryServerInterceptor) (any, error) {
			return &pb.HealthCheckResponse{}, nil
		},
	}}}
	if err := s.RegisterService(legacy, nil); err != nil {
		t.Fatal(err)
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

func TestListenerReservedUntilStop(t *testing.T) {
	var (
		duplicate *grpc.Transporter
		tr        = grpc.NewTransporter(grpc.WithServerAddr("127.0.0.1:0"))
	)
	defer tr.Close()
	s, err := tr.NewServer()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if s.Endpoint().Address() != s.Addr() {
		t.Fatal("advertised port differs from listener")
	}
	if other, err := net.Listen("tcp", s.Addr()); err == nil {
		other.Close()
		t.Fatal("port was not reserved")
	}
	duplicate = grpc.NewTransporter(grpc.WithServerAddr(s.Addr()))
	defer duplicate.Close()
	if other, err := duplicate.NewServer(); err == nil || other != nil {
		t.Fatalf("occupied port: server=%T err=%v", other, err)
	}
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("late start: %v", err)
	}
	other, err := net.Listen("tcp", s.Addr())
	if err != nil {
		t.Fatalf("socket still bound after stop: %v", err)
	}
	other.Close()
}

type blockedHandshake struct {
	credentials.TransportCredentials
	entered chan struct{}
	release chan struct{}
}

func (c *blockedHandshake) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	// A credential may manage its own deadline before it finishes.
	_ = raw.SetDeadline(time.Time{})
	close(c.entered)
	<-c.release
	return nil, nil, context.Canceled
}

func TestShutdownInterruptsHandshake(t *testing.T) {
	cred := &blockedHandshake{TransportCredentials: insecure.NewCredentials(), entered: make(chan struct{}), release: make(chan struct{})}
	s, _ := healthServer(t, health.NewServer(), grpc.WithServerOptions(grpcapi.Creds(cred)), grpc.WithServerShutdownTimeout(40*time.Millisecond))
	defer close(cred.release)
	conn, err := net.DialTimeout("tcp", s.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case <-cred.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("handshake did not start")
	}
	done := make(chan error, 1)
	go func() { done <- s.Stop() }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stop waited for handshake")
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("expected closed socket, got %v", err)
	}
}

func TestConcurrentStartStop(t *testing.T) {
	tr := grpc.NewTransporter(grpc.WithServerAddr("127.0.0.1:0"))
	defer tr.Close()
	for range 20 {
		s, err := tr.NewServer()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- s.Start() }()
		if err := s.Stop(); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("lost concurrent stop")
		}
	}
}

type copiedPeerConn struct{ net.Conn }

func (c copiedPeerConn) RemoteAddr() net.Addr {
	addr := *c.Conn.RemoteAddr().(*net.TCPAddr)
	return &addr
}

// The first socket belongs to another protocol, the second serves a real RPC,
// and the third keeps native GracefulStop and Stop waiting in a handshake.
type dispatchCredentials struct {
	credentials.TransportCredentials
	count      atomic.Int32
	dispatched chan net.Conn
	entered    chan struct{}
	release    chan struct{}
}

func (c *dispatchCredentials) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	switch c.count.Add(1) {
	case 1:
		c.dispatched <- conn
		return nil, nil, credentials.ErrConnDispatched
	case 2:
		return c.TransportCredentials.ServerHandshake(copiedPeerConn{conn})
	default:
		close(c.entered)
		<-c.release
		return nil, nil, io.EOF
	}
}

func TestForcedStopPreservesDispatchedConnection(t *testing.T) {
	var (
		dispatched net.Conn
		buf        = make([]byte, 2)
		cred       = &dispatchCredentials{
			TransportCredentials: insecure.NewCredentials(),
			dispatched:           make(chan net.Conn, 1),
			entered:              make(chan struct{}),
			release:              make(chan struct{}),
		}
	)
	s, tr := healthServer(t, health.NewServer(), grpc.WithServerOptions(grpcapi.Creds(cred)), grpc.WithServerShutdownTimeout(50*time.Millisecond))
	defer close(cred.release)
	other, err := net.DialTimeout("tcp", s.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	dispatched = <-cred.dispatched
	defer dispatched.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	stream, err := pb.NewHealthClient(connection(t, tr, "direct://"+s.Addr())).Watch(ctx, &pb.HealthCheckRequest{}, grpcapi.WaitForReady(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stream.Recv(); err != nil {
		t.Fatal(err)
	}
	blocked, err := net.DialTimeout("tcp", s.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer blocked.Close()
	<-cred.entered
	if err := s.Stop(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err = stream.Recv(); err == nil || ctx.Err() != nil {
		t.Fatalf("active stream not interrupted: %v", err)
	}
	if err := other.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatched.Write([]byte("ok")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(other, buf); err != nil || string(buf) != "ok" {
		t.Fatalf("dispatched connection: %q, %v", buf, err)
	}
}

// Some native server credentials only override the server handshake.
type handshakeOnlyCredentials struct {
	credentials.TransportCredentials
	calls atomic.Int32
}

func (c *handshakeOnlyCredentials) ServerHandshake(raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	c.calls.Add(1)
	return raw, nil, nil
}

func TestHandshakeOnlyCredentials(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Second} {
		cred := &handshakeOnlyCredentials{}
		s, tr := healthServer(t, health.NewServer(), grpc.WithServerShutdownTimeout(timeout), grpc.WithServerOptions(grpcapi.Creds(cred)))
		if err := checkHealth(t, connection(t, tr, "direct://"+s.Addr())); err != nil {
			t.Fatal(err)
		}
		if s.Endpoint().IsSecure() || cred.calls.Load() != 1 {
			t.Fatalf("endpoint=%s handshakes=%d", s.Endpoint(), cred.calls.Load())
		}
	}
}

func TestTypedNilServerCredentials(t *testing.T) {
	tr := grpc.NewTransporter(grpc.WithServerOptions(grpcapi.Creds((*handshakeOnlyCredentials)(nil))))
	defer tr.Close()
	s, err := tr.NewServer()
	if s != nil || !errors.Is(err, errors.ErrInvalidArgument) {
		t.Fatalf("server=%T, err=%v", s, err)
	}
}
