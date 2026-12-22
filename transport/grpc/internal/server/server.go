package server

import (
	"context"
	"net"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/dobyte/due/v2/core/endpoint"
	xnet "github.com/dobyte/due/v2/core/net"
	"github.com/dobyte/due/v2/errors"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

const scheme = "grpc"

// Server is a microservice server that wraps a gRPC server and exposes generic start, stop and
// registration capabilities.
type Server struct {
	listenAddr      string
	exposeAddr      string
	endpoint        *endpoint.Endpoint
	server          *grpc.Server
	shutdownTimeout time.Duration
	mu              sync.Mutex
	started         bool
	stopped         bool
	stopOnce        sync.Once
	stopErr         error
}

// Options holds the server options.
type Options struct {
	Addr            string
	Expose          bool
	KeyFile         string
	CertFile        string
	ServerOpts      []grpc.ServerOption
	ShutdownTimeout time.Duration
}

// NewServer returns a new microservice server.
//
// It parses the listen and expose addresses, and enables the TLS certificate and the unified
// recovery interceptor as needed.
func NewServer(opts *Options) (*Server, error) {
	listenAddr, exposeAddr, err := xnet.ParseAddr(opts.Addr, opts.Expose)
	if err != nil {
		return nil, err
	}

	isSecure := false
	serverOpts := make([]grpc.ServerOption, 0, len(opts.ServerOpts)+4)
	serverOpts = append(serverOpts, grpc.ChainUnaryInterceptor(recoverInterceptor), grpc.ChainStreamInterceptor(recoverStream))
	serverOpts = append(serverOpts, opts.ServerOpts...)
	if opts.ShutdownTimeout > 0 {
		// Only the forced fallback uses Stop. Waiting for a handler that
		// ignores cancellation there would defeat the drain deadline.
		serverOpts = append(serverOpts, grpc.WaitForHandlers(false))
	}
	if opts.CertFile != "" && opts.KeyFile != "" {
		cred, err := credentials.NewServerTLSFromFile(opts.CertFile, opts.KeyFile)
		if err != nil {
			return nil, err
		}
		serverOpts = append(serverOpts, grpc.Creds(cred))
		isSecure = true
	}

	s := &Server{shutdownTimeout: opts.ShutdownTimeout}
	s.listenAddr = listenAddr
	s.exposeAddr = exposeAddr
	s.server = grpc.NewServer(serverOpts...)
	s.endpoint = endpoint.NewEndpoint(scheme, exposeAddr, isSecure)

	return s, nil
}

// Addr returns the server listening address.
func (s *Server) Addr() string {
	return s.listenAddr
}

// Scheme returns the server protocol scheme.
func (s *Server) Scheme() string {
	return scheme
}

// Endpoint returns the service endpoint.
func (s *Server) Endpoint() *endpoint.Endpoint {
	return s.endpoint
}

// Start starts the server.
//
// It resolves the listening address and starts the gRPC service.
func (s *Server) Start() error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.ErrServerClosed
	}
	if s.started {
		s.mu.Unlock()
		return errors.ErrServerStarted
	}
	listener, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	s.started = true
	s.mu.Unlock()

	if err := s.server.Serve(listener); err != grpc.ErrServerStopped {
		return err
	}
	// Stop won the race between binding the listener and entering Serve.
	return nil
}

// Stop drains RPCs once. A forced shutdown returns context.DeadlineExceeded.
func (s *Server) Stop() error {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		s.mu.Unlock()

		if s.shutdownTimeout <= 0 {
			s.server.GracefulStop()
			return
		}
		done := make(chan struct{})
		go func() {
			s.server.GracefulStop()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(s.shutdownTimeout):
			s.server.Stop()
			// GracefulStop can still be waiting for application handlers.
			s.stopErr = context.DeadlineExceeded
		}
	})
	return s.stopErr
}

// RegisterService validates registrations before gRPC can terminate the process.
func (s *Server) RegisterService(desc, service any) error {
	var sd grpc.ServiceDesc
	switch v := desc.(type) {
	case grpc.ServiceDesc:
		sd = v
	case *grpc.ServiceDesc:
		if v == nil {
			return errors.ErrInvalidServiceDesc
		}
		sd = *v
	default:
		return errors.ErrInvalidServiceDesc
	}
	if sd.ServiceName == "" || !validService(sd.HandlerType, service) {
		return errors.ErrInvalidServiceDesc
	}
	// Descriptors are often package globals shared by several servers.
	sd.Methods = slices.Clone(sd.Methods)
	sd.Streams = slices.Clone(sd.Streams)
	for i, method := range sd.Methods {
		if method.Handler == nil || method.MethodName == "" {
			return errors.ErrInvalidServiceDesc
		}
		sd.Methods[i].Handler = protectMethod(method.Handler)
	}
	for _, stream := range sd.Streams {
		if stream.Handler == nil || stream.StreamName == "" {
			return errors.ErrInvalidServiceDesc
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return errors.ErrServerClosed
	}
	if s.started {
		return errors.ErrServerStarted
	}
	if _, exists := s.server.GetServiceInfo()[sd.ServiceName]; exists {
		return errors.ErrServiceRegisterFailed
	}
	s.server.RegisterService(&sd, service)
	return nil
}

func validService(handlerType, service any) bool {
	if service == nil {
		// gRPC permits self-contained legacy handlers without a provider.
		return true
	}
	ht := reflect.TypeOf(handlerType)
	if ht == nil || ht.Kind() != reflect.Pointer || ht.Elem().Kind() != reflect.Interface {
		return false
	}
	v := reflect.ValueOf(service)
	return !(v.Kind() == reflect.Pointer && v.IsNil()) && v.Type().Implements(ht.Elem())
}
