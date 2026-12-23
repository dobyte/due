package server

import (
	"context"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/dobyte/due/v2/core/endpoint"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"github.com/dobyte/due/v2/utils/xreflect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

const scheme = "grpc"

// Server is a microservice server that wraps a gRPC server and exposes generic start, stop and
// registration capabilities.
type Server struct {
	listenAddr      string
	listener        *listener
	endpoint        *endpoint.Endpoint
	server          *grpc.Server
	shutdownTimeout time.Duration
	mu              sync.Mutex
	started         bool
	stopped         bool
	stopOnce        sync.Once
	stopErr         error
	forceDone       chan struct{}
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
	var (
		isSecure   bool
		serverOpts = make([]grpc.ServerOption, 0, len(opts.ServerOpts)+5)
	)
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

	native := grpc.NewServer(serverOpts...)
	if len(opts.ServerOpts) > 0 && !isSecure {
		cred, err := serverCredentials(native)
		if err != nil {
			native.Stop()
			return nil, err
		}
		if cred != nil {
			if xreflect.IsNil(cred) {
				native.Stop()
				return nil, errors.ErrInvalidArgument
			}
			isSecure = advertisesTLS(cred)
		}
		if cred != nil && opts.ShutdownTimeout > 0 {
			// Reapply the options with a decorator on the effective credentials.
			// Stop any stream workers on the unused server before rebuilding.
			native.Stop()
			native = grpc.NewServer(append(serverOpts, grpc.Creds(trackingCredentials{cred}))...)
		}
	}
	ln, listenAddr, exposeAddr, err := listen(opts.Addr, opts.Expose)
	if err != nil {
		native.Stop()
		return nil, err
	}
	s := &Server{
		server:          native,
		shutdownTimeout: opts.ShutdownTimeout,
		listener:        ln,
		listenAddr:      listenAddr,
	}
	s.endpoint = endpoint.NewEndpoint(scheme, exposeAddr, isSecure)

	return s, nil
}

// Some server-only implementations embed a nil TransportCredentials and
// supply just ServerHandshake. Preserve their previous endpoint flag when
// Info is unavailable, without replacing or bypassing the actual handshake.
func advertisesTLS(cred credentials.TransportCredentials) (secure bool) {
	defer func() {
		if recover() != nil {
			log.Warn("grpc server credentials Info failed, retaining is_secure=false")
		}
	}()
	return cred.Info().SecurityProtocol == "tls"
}

// grpc-go v1.86.0 exposes neither a getter for the effective credentials
// nor a handshake-result hook. Read only the checked interface on a fresh,
// unserved server. Never write private fields or guess offsets. Fail setup
// on layout drift rather than silently closing another protocol's sockets.
func serverCredentials(s *grpc.Server) (credentials.TransportCredentials, error) {
	opts := reflect.ValueOf(s).Elem().FieldByName("opts")
	if opts.Kind() == reflect.Struct {
		field := opts.FieldByName("creds")
		if field.CanAddr() && field.Type() == reflect.TypeFor[credentials.TransportCredentials]() {
			if field.IsNil() {
				return nil, nil
			}
			value := reflect.NewAt(field.Type(), field.Addr().UnsafePointer()).Elem()
			if cred, ok := value.Interface().(credentials.TransportCredentials); ok {
				return cred, nil
			}
		}
	}
	return nil, errors.New("unsupported grpc server credentials layout")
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
// The socket is already listening when NewServer returns, before registration.
func (s *Server) Start() error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		// A scheduled Start may run after the component has stopped.
		return nil
	}
	if s.started {
		s.mu.Unlock()
		return errors.ErrServerStarted
	}
	s.started = true
	s.mu.Unlock()

	err := s.server.Serve(s.listener)
	s.mu.Lock()
	forceDone := s.forceDone
	s.mu.Unlock()
	if forceDone != nil {
		// Join native cleanup here, outside the caller's drain deadline.
		<-forceDone
	}
	if err == grpc.ErrServerStopped {
		// Stop won the race between binding the listener and entering Serve.
		return nil
	}
	return err
}

// Stop drains RPCs once. A forced shutdown returns context.DeadlineExceeded.
func (s *Server) Stop() error {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		started := s.started
		s.mu.Unlock()
		if !started {
			_ = s.listener.Close()
			s.server.Stop()
			return
		}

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
			// Both native stop methods wait for in-progress handshakes.
			// Close the sockets now and let gRPC finish cleanup when any
			// custom handshake or handler returns.
			forceDone := make(chan struct{})
			s.mu.Lock()
			s.forceDone = forceDone
			s.mu.Unlock()
			s.listener.abort()
			go func() {
				s.server.Stop()
				close(forceDone)
			}()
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
	// gRPC stores both kinds in one map keyed by method name.
	names := make(map[string]bool, len(sd.Methods)+len(sd.Streams))
	for i, method := range sd.Methods {
		if method.Handler == nil || method.MethodName == "" || names[method.MethodName] {
			return errors.ErrInvalidServiceDesc
		}
		names[method.MethodName] = true
		sd.Methods[i].Handler = protectMethod(method.Handler)
	}
	for _, stream := range sd.Streams {
		if stream.Handler == nil || stream.StreamName == "" || names[stream.StreamName] ||
			(!stream.ClientStreams && !stream.ServerStreams) {
			return errors.ErrInvalidServiceDesc
		}
		names[stream.StreamName] = true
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
		// Legacy self-contained descriptors do not require an implementation.
		return handlerType == nil
	}
	ht := reflect.TypeOf(handlerType)
	if ht == nil || ht.Kind() != reflect.Pointer || ht.Elem().Kind() != reflect.Interface {
		return false
	}
	v := reflect.ValueOf(service)
	return !(v.Kind() == reflect.Pointer && v.IsNil()) && v.Type().Implements(ht.Elem())
}
