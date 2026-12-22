package server

import (
	"context"
	"runtime"

	"github.com/dobyte/due/v2/log"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// recoverInterceptor is a unary call recovery interceptor.
//
// It catches panics raised while the handler is running, logs them and returns an internal error to
// the client.
func recoverInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
	defer recoverRPC(&err)
	return handler(ctx, req)
}

func recoverStream(srv any, stream grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer recoverRPC(&err)
	return handler(srv, stream)
}

// gRPC invokes a native UnaryInterceptor outside ChainUnaryInterceptor.
// Guard the descriptor as well, including its decoder and that outer interceptor.
func protectMethod(handler grpc.MethodHandler) grpc.MethodHandler {
	return func(srv any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (resp any, err error) {
		defer recoverRPC(&err)
		return handler(srv, ctx, decode, interceptor)
	}
}

func recoverRPC(err *error) {
	if r := recover(); r != nil {
		switch r.(type) {
		case runtime.Error:
			log.Error(r)
		default:
			log.Errorf("panic error: %v", r)
		}

		*err = status.Error(codes.Internal, "internal server error")
	}
}
