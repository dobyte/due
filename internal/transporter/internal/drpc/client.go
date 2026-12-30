package drpc

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/log"
	"golang.org/x/sync/errgroup"
)

type Client struct {
	mu      sync.Mutex // Serializes Establish and Close without locking the send path.
	ctx     context.Context
	cancel  context.CancelFunc
	opts    *ClientOptions
	addr    *net.TCPAddr
	idx     atomic.Uint64
	conns   []*ClientConn
	waiters sync.Pool // Successful calls share idle response channels and stopped timers across connections.
}

func NewClient(addr string, opts *ClientOptions) (*Client, error) {
	tcpAddr, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		return nil, err
	}

	c := &Client{}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.addr = tcpAddr
	c.opts = opts
	c.conns = make([]*ClientConn, 0, c.opts.ConnNum)

	return c, nil
}

// Establish establishes the configured number of connections.
//
// It tries repeatedly until the requested number of connections is reached. Failures are retried
// with exponential backoff to avoid busy waiting, and the wait can be canceled through the
// optional context.
func (c *Client) Establish(ctx ...context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		return errors.ErrClientClosed
	}

	var (
		delay  time.Duration
		ct     context.Context
		cancel context.CancelFunc
		parent = context.Background()
		num    = c.opts.ConnNum - len(c.conns)
	)
	if len(ctx) > 0 && ctx[0] != nil {
		parent = ctx[0]
	}

	// All parallel dials, handshakes and retries share one establishment budget.
	if c.opts.DialTimeout > 0 {
		ct, cancel = context.WithTimeout(parent, c.opts.DialTimeout)
	} else {
		ct, cancel = context.WithCancel(parent)
	}
	defer cancel()
	defer context.AfterFunc(c.ctx, cancel)()

	for num > 0 {
		if err := ct.Err(); err != nil {
			return err
		}

		conns, err := c.doEstablish(ct, num)

		if len(conns) > 0 {
			delay = 0
			c.conns = append(c.conns, conns...)
			num -= len(conns)
		}

		if err := ct.Err(); err != nil {
			return err
		}
		if num <= 0 {
			break
		}

		if err != nil {
			log.Warnf("doEstablish failed: %v", err)
		}

		if delay == 0 {
			delay = 5 * time.Millisecond
		} else {
			delay *= 2
		}
		if delay > time.Second {
			delay = time.Second
		}

		select {
		case <-ct.Done():
			return ct.Err()
		case <-time.After(delay):
		}
	}

	return nil
}

// doEstablish establishes up to num connections concurrently.
func (c *Client) doEstablish(ctx context.Context, num int) ([]*ClientConn, error) {
	var (
		mu    sync.Mutex
		eg    errgroup.Group
		conns = make([]*ClientConn, 0, num)
	)

	for range num {
		eg.Go(func() error {
			conn := newClientConn(c)

			if err := conn.dial(ctx); err != nil {
				conn.destroy()
				return err
			}

			mu.Lock()
			conns = append(conns, conn)
			mu.Unlock()

			return nil
		})
	}

	if err := eg.Wait(); err != nil {
		return conns, err
	}

	return conns, nil
}

// Drain ends writes on all established connections before Close. The caller
// stops producers first. One failed connection must not cancel other writers.
func (c *Client) Drain(ctx context.Context) error {
	var group errgroup.Group
	for _, conn := range c.conns {
		group.Go(func() error { return conn.drain(ctx) })
	}
	return group.Wait()
}

// Close closes every connection of the client and wakes up all waiters.
//
// The connection slice no longer changes after Establish completes, so it is kept intact here and
// only each connection is marked as closed. This keeps concurrent Call and Send safe while they
// load a connection, and a closed connection rejects new sends through its closed flag.
func (c *Client) Close() error {
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, conn := range c.conns {
		if conn != nil {
			conn.destroy()
		}
	}
	return nil
}

// Call sends a request and waits for its response.
func (c *Client) Call(ctx context.Context, seq uint64, buf *buffer.NocopyBuffer, idx ...int64) (buffer.Buffer, error) {
	return c.CallFrame(ctx, seq, buf, idx...)
}

// CallFrame takes ownership of a complete request frame, including on failure.
// It selects a connection exactly as Call does.
func (c *Client) CallFrame(ctx context.Context, seq uint64, buf buffer.Buffer, idx ...int64) (buffer.Buffer, error) {
	conn, err := c.doLoadConn(ctx, idx...)
	if err != nil {
		buf.Release()
		return nil, err
	}
	// Retirement must not interrupt an RPC, including its reconnect and
	// response wait. Explicit Close remains able to wake blocked callers.
	conn.calls.RLock()
	res, err := conn.call(ctx, seq, buf)
	conn.calls.RUnlock()
	return res, err
}

// Push sends a message without waiting for a response.
func (c *Client) Push(ctx context.Context, buf buffer.Buffer, idx ...int64) error {
	if conn, err := c.doLoadConn(ctx, idx...); err != nil {
		buf.Release()
		return err
	} else {
		return conn.push(ctx, buf)
	}
}

// doLoadConn returns a connection, selected by idx or in round-robin order.
func (c *Client) doLoadConn(ctx context.Context, idx ...int64) (*ClientConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if n := len(c.conns); n > 0 {
		if len(idx) > 0 && idx[0] >= 0 {
			return c.conns[idx[0]%int64(n)], nil
		} else {
			return c.conns[(c.idx.Add(1)-1)%uint64(n)], nil
		}
	}

	return nil, errors.ErrClientClosed
}

// A rebuilt pool must not replay replies from the server's previous queue.
// Reconnecting an existing ClientConn still uses its original epoch.
var connectionEpoch atomic.Uint64

func nextEpoch(counter *atomic.Uint64) uint64 {
	if epoch := counter.Add(1); epoch == 0 {
		return counter.Add(1)
	} else {
		return epoch
	}
}

// tryRetire stops admission only when every connection is between RPCs.
// Canceling life interrupts blocked queue producers but leaves session writers
// running until Drain has flushed all accepted frames.
func (c *Client) tryRetire() bool {
	for i, conn := range c.conns {
		if !conn.calls.TryLock() {
			for _, locked := range c.conns[:i] {
				locked.calls.Unlock()
			}
			return false
		}
	}
	for _, conn := range c.conns {
		conn.closed.Store(true)
		conn.cancel()
		conn.calls.Unlock()
	}
	return true
}
