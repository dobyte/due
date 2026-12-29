package node

import (
	"context"
	"sync/atomic"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/internal/transporter/internal/codes"
	"github.com/dobyte/due/v2/internal/transporter/internal/drpc"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
)

type Client struct {
	seq atomic.Uint64
	cli *drpc.Client
}

func NewClient(cli *drpc.Client) *Client {
	return &Client{
		cli: cli,
	}
}

// Close closes the client and releases its connections.
func (c *Client) Close() error {
	return c.cli.Close()
}

// Trigger triggers an event on the node.
func (c *Client) Trigger(ctx context.Context, event cluster.Event, cid, uid int64) error {
	return c.cli.Push(ctx, protocol.EncodeTriggerReqFrame(0, event, cid, uid), cid)
}

// DeliverReqHeadroom returns the space needed to prepend the deliver header.
func DeliverReqHeadroom() int {
	return protocol.DeliverReqHeadroom()
}

// Deliver delivers a message to the node.
func (c *Client) Deliver(ctx context.Context, cid, uid int64, buf buffer.Buffer) error {
	if payload, ok := buf.(*buffer.Bytes); ok {
		return c.cli.Push(ctx, protocol.EncodeDeliverReqBuffer(0, cid, uid, payload), cid)
	}

	return c.cli.Push(ctx, protocol.EncodeDeliverReq(0, cid, uid, buf), cid)
}

// GetState returns the state of the node.
func (c *Client) GetState(ctx context.Context) (cluster.State, error) {
	var (
		seq = c.doGenSequence()
		req = protocol.EncodeGetStateReqFrame(seq)
	)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return 0, err
	}

	code, state, err := protocol.DecodeGetStateRes(res)

	res.Release()

	if err != nil {
		return 0, err
	} else {
		return state, codes.CodeToError(code)
	}
}

// SetState sets the state of the node.
func (c *Client) SetState(ctx context.Context, state cluster.State) error {
	var (
		seq = c.doGenSequence()
		req = protocol.EncodeSetStateReqFrame(seq, state)
	)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return err
	}

	code, err := protocol.DecodeSetStateRes(res)

	res.Release()

	if err != nil {
		return err
	} else {
		return codes.CodeToError(code)
	}
}

// doGenSequence generates a sequence number, skipping the value 0.
func (c *Client) doGenSequence() uint64 {
	if seq := c.seq.Add(1); seq == 0 {
		return c.seq.Add(1)
	} else {
		return seq
	}
}
