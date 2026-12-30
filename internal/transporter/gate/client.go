package gate

import (
	"context"
	"sync/atomic"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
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

// Close closes the underlying client and its connections.
func (c *Client) Close() error {
	return c.cli.Close()
}

// PushReqHeadroom returns the headroom required to prepend a push request header in place.
func PushReqHeadroom() int {
	return protocol.PushReqHeadroom()
}

// Bind binds the connection cid and user uid together.
func (c *Client) Bind(ctx context.Context, cid, uid int64) error {
	var (
		seq = c.doGenSequence()
		req = protocol.EncodeBindReqFrame(seq, cid, uid)
	)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return err
	}

	code, err := protocol.DecodeBindRes(res)

	res.Release()

	if err != nil {
		return err
	} else {
		return codes.CodeToError(code)
	}
}

// Unbind unbinds the user from its connection.
func (c *Client) Unbind(ctx context.Context, uid int64) error {
	var (
		seq = c.doGenSequence()
		req = protocol.EncodeUnbindReqFrame(seq, uid)
	)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return err
	}

	code, err := protocol.DecodeUnbindRes(res)

	res.Release()

	if err != nil {
		return err
	} else {
		return codes.CodeToError(code)
	}
}

// GetIP returns the client IP of the target session.
func (c *Client) GetIP(ctx context.Context, kind cluster.Session, target int64) (string, error) {
	var (
		seq = c.doGenSequence()
		req = protocol.EncodeGetIPReqFrame(seq, kind, target)
	)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return "", err
	}

	code, ip, err := protocol.DecodeGetIPRes(res)

	res.Release()

	if err != nil {
		return "", err
	}

	return ip, codes.CodeToError(code)
}

// Stat returns the total number of sessions of the given kind.
func (c *Client) Stat(ctx context.Context, kind cluster.Session) (int64, error) {
	seq := c.doGenSequence()
	req := protocol.EncodeStatReqFrame(seq, kind)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return 0, err
	}

	code, total, err := protocol.DecodeStatRes(res)

	res.Release()

	if err != nil {
		return 0, err
	} else {
		return int64(total), codes.CodeToError(code)
	}
}

// IsOnline reports whether the target session is online.
func (c *Client) IsOnline(ctx context.Context, kind cluster.Session, target int64) (bool, error) {
	seq := c.doGenSequence()
	req := protocol.EncodeIsOnlineReqFrame(seq, kind, target)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return false, err
	}

	code, isOnline, err := protocol.DecodeIsOnlineRes(res)

	res.Release()

	if err != nil {
		return false, err
	} else {
		return isOnline, codes.CodeToError(code)
	}
}

// Disconnect disconnects the target session.
func (c *Client) Disconnect(ctx context.Context, kind cluster.Session, target int64, force bool) error {
	var (
		seq = c.doGenSequence()
		req = protocol.EncodeDisconnectReqFrame(seq, kind, target, force)
	)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return err
	}

	code, err := protocol.DecodeDisconnectRes(res)

	res.Release()

	if err != nil {
		return err
	} else {
		return codes.CodeToError(code)
	}
}

// Push pushes a message to the target. When ack is true it waits for the response.
func (c *Client) Push(ctx context.Context, kind cluster.Session, target int64, disconnect bool, buf buffer.Buffer, ack bool) error {
	var (
		seq uint64
		req buffer.Buffer
	)
	if ack {
		seq = c.doGenSequence()
	}
	if payload, ok := buf.(*buffer.Bytes); ok {
		req = protocol.EncodePushFrame(seq, kind, target, disconnect, payload)
	} else {
		req = protocol.EncodePushReq(seq, kind, target, disconnect, buf)
	}
	if !ack {
		return c.cli.Push(ctx, req, target)
	}

	// ACKs use round-robin selection, independent of the target.
	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return err
	}
	code, err := protocol.DecodePushRes(res)
	res.Release()
	if err != nil {
		return err
	}
	return codes.CodeToError(code)
}

// Multicast pushes a message to multiple targets. When ack is true it waits for the response and
// returns the number of targets that received the message.
func (c *Client) Multicast(ctx context.Context, kind cluster.Session, targets []int64, disconnect bool, buf buffer.Buffer, ack bool) (int64, error) {
	if len(targets) > 1<<16-1 {
		buf.Release()
		return 0, errors.ErrInvalidArgument
	}

	if ack {
		seq := c.doGenSequence()
		req := protocol.EncodeMulticastReq(seq, kind, targets, disconnect, buf)

		res, err := c.cli.Call(ctx, seq, req)
		if err != nil {
			return 0, err
		}

		code, total, err := protocol.DecodeMulticastRes(res)

		res.Release()

		if err != nil {
			return 0, err
		} else {
			return int64(total), codes.CodeToError(code)
		}
	} else {
		return 0, c.cli.Push(ctx, protocol.EncodeMulticastReq(0, kind, targets, disconnect, buf))
	}
}

// BroadcastFrame transfers the packed message into a shareable no-ACK frame.
func BroadcastFrame(kind cluster.Session, disconnect bool, message buffer.Buffer) buffer.Buffer {
	return protocol.EncodeBroadcastFrame(kind, disconnect, message)
}

// PublishFrame returns a shareable no-ACK frame, or nil without taking
// ownership if the channel is too long.
func PublishFrame(channel string, disconnect bool, message buffer.Buffer) buffer.Buffer {
	return protocol.EncodePublishFrame(channel, disconnect, message)
}

// PushFrame consumes one reference to a complete no-ACK frame, even on error.
func (c *Client) PushFrame(ctx context.Context, frame buffer.Buffer) error {
	return c.cli.Push(ctx, frame)
}

// Broadcast pushes a message to all sessions. When ack is true it waits for the response and
// returns the number of sessions that received the message.
func (c *Client) Broadcast(ctx context.Context, kind cluster.Session, disconnect bool, buf buffer.Buffer, ack bool) (int64, error) {
	if ack {
		seq := c.doGenSequence()
		req := protocol.EncodeBroadcastReq(seq, kind, disconnect, buf)

		res, err := c.cli.Call(ctx, seq, req)
		if err != nil {
			return 0, err
		}

		code, total, err := protocol.DecodeBroadcastRes(res)

		res.Release()

		if err != nil {
			return 0, err
		} else {
			return int64(total), codes.CodeToError(code)
		}
	} else {
		return 0, c.PushFrame(ctx, BroadcastFrame(kind, disconnect, buf))
	}
}

// Publish publishes a message to a channel. When ack is true it waits for the response and returns
// the number of sessions that received the message.
func (c *Client) Publish(ctx context.Context, channel string, disconnect bool, buf buffer.Buffer, ack bool) (int64, error) {
	if len(channel) > 1<<8-1 {
		buf.Release()
		return 0, errors.ErrInvalidArgument
	}

	if ack {
		seq := c.doGenSequence()
		req := protocol.EncodePublishReq(seq, channel, disconnect, buf)

		res, err := c.cli.Call(ctx, seq, req)
		if err != nil {
			return 0, err
		}

		code, total, err := protocol.DecodePublishRes(res)

		res.Release()

		if err != nil {
			return 0, err
		} else {
			return int64(total), codes.CodeToError(code)
		}
	} else {
		return 0, c.PushFrame(ctx, PublishFrame(channel, disconnect, buf))
	}
}

// Subscribe subscribes the targets to a channel.
func (c *Client) Subscribe(ctx context.Context, kind cluster.Session, targets []int64, channel string) error {
	if len(targets) > 1<<16-1 {
		return errors.ErrInvalidArgument
	}

	if len(channel) > 1<<8-1 {
		return errors.ErrInvalidArgument
	}

	seq := c.doGenSequence()
	req := protocol.EncodeSubscribeReqFrame(seq, kind, targets, channel)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return err
	}

	code, err := protocol.DecodeSubscribeRes(res)

	res.Release()

	if err != nil {
		return err
	} else {
		return codes.CodeToError(code)
	}
}

// Unsubscribe unsubscribes the targets from a channel.
func (c *Client) Unsubscribe(ctx context.Context, kind cluster.Session, targets []int64, channel string) error {
	if len(targets) > 1<<16-1 {
		return errors.ErrInvalidArgument
	}

	if len(channel) > 1<<8-1 {
		return errors.ErrInvalidArgument
	}

	seq := c.doGenSequence()
	req := protocol.EncodeUnsubscribeReqFrame(seq, kind, targets, channel)

	res, err := c.cli.CallFrame(ctx, seq, req)
	if err != nil {
		return err
	}

	code, err := protocol.DecodeUnsubscribeRes(res)

	res.Release()

	if err != nil {
		return err
	} else {
		return codes.CodeToError(code)
	}
}

// GetState returns the state of the gate.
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

// SetState sets the state of the gate.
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
func (c *Client) doGenSequence() (seq uint64) {
	if seq := c.seq.Add(1); seq == 0 {
		return c.seq.Add(1)
	} else {
		return seq
	}
}
