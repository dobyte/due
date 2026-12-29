package client

import (
	"context"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type unaryLimiter struct {
	lifetime context.Context
	slots    chan struct{}
	timeout  time.Duration
}

func (l *unaryLimiter) intercept(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	select {
	case l.slots <- struct{}{}:
	default:
		if err := l.enqueue(ctx); err != nil {
			return err
		}
	}
	// Cancellation can race with admission. Release even if the invoker panics.
	defer func() { <-l.slots }()
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	if l.lifetime.Err() != nil {
		return status.Error(codes.Unavailable, "grpc client closed")
	}
	return invoke(ctx, method, req, reply, cc, opts...)
}

func (l *unaryLimiter) enqueue(ctx context.Context) error {
	var (
		deadline time.Time
		timeout  <-chan time.Time
	)
	if l.timeout > 0 {
		deadline = time.Now().Add(l.timeout)
		timer := time.NewTimer(l.timeout)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	case <-l.lifetime.Done():
		return status.Error(codes.Unavailable, "grpc client closed")
	case <-timeout:
		return status.Error(codes.DeadlineExceeded, "grpc client queue timeout")
	case l.slots <- struct{}{}:
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			<-l.slots
			return status.Error(codes.DeadlineExceeded, "grpc client queue timeout")
		}
		return nil
	}
}
