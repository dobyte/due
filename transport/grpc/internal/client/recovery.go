package client

import (
	"context"
	"sync/atomic"
	"time"

	iresolver "github.com/dobyte/due/transport/grpc/v2/internal/resolver"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/resolver"
	"google.golang.org/grpc/status"
)

// recoveryResolver observes one channel. Rebuilding after idle replaces the
// subscription so a late delivery from the old one cannot open a new window.
type recoveryResolver struct {
	resolver.Builder
	empty   *atomic.Bool
	wait    time.Duration
	current atomic.Pointer[recoveryConn]
}

type recoveryConn struct {
	resolver.ClientConn
	owner     *recoveryResolver
	populated bool // updated by the subscription's single sender
	until     atomic.Pointer[time.Time]
}

func (r *recoveryResolver) OverrideAuthority(target resolver.Target) string {
	return iresolver.Authority(target)
}

func (r *recoveryResolver) Build(target resolver.Target, cc resolver.ClientConn, opts resolver.BuildOptions) (resolver.Resolver, error) {
	c := &recoveryConn{ClientConn: cc, owner: r}
	r.current.Store(c)
	return r.Builder.Build(target, c, opts)
}

func (c *recoveryConn) UpdateState(state resolver.State) error {
	populated := len(state.Addresses) != 0
	if !populated && c.populated && c.owner.empty.Load() {
		until := time.Now().Add(c.owner.wait)
		c.until.Store(&until)
	}
	// Always withdraw stale addresses immediately, even during recovery.
	err := c.ClientConn.UpdateState(state)
	c.populated = populated
	if populated {
		c.until.Store(nil)
	}
	return err
}

func (r *recoveryResolver) intercept(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoke grpc.UnaryInvoker, opts ...grpc.CallOption) error {
	if c := r.current.Load(); c != nil {
		if until := c.until.Load(); until != nil && time.Now().Before(*until) &&
			!explicitReadiness(opts) && cc.GetState() == connectivity.TransientFailure {
			wait, cancel := context.WithDeadline(ctx, *until)
			cc.WaitForStateChange(wait, connectivity.TransientFailure)
			cancel()
			if err := ctx.Err(); err != nil {
				return status.FromContextError(err).Err()
			}
		}
	}
	// Preserve the caller's deadline and invoke exactly once, including when
	// the window expires. grpc-go still owns readiness and retry semantics.
	return invoke(ctx, method, req, reply, cc, opts...)
}

func explicitReadiness(opts []grpc.CallOption) bool {
	for _, opt := range opts {
		switch opt.(type) {
		case grpc.FailFastCallOption, *grpc.FailFastCallOption:
			return true
		}
	}
	return false
}
