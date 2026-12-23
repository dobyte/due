package client

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"time"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
	"github.com/tinylib/msgp/msgp"
	"github.com/vmihailenco/msgpack/v5"
)

func (p *peer) shutdown(err error) {
	if !p.closed.CompareAndSwap(false, true) {
		return
	}
	p.retire()
	close(p.done)
	p.conn.Close()
	p.pendingMu.Lock()
	pending := p.pending
	p.pending = nil
	p.pendingMu.Unlock()
	for _, call := range pending {
		call.done <- response{err: err}
	}
	p.key.plugins.DoClientConnectionClose(p.conn)
}

func (p *peer) readLoop() {
	reader := bufio.NewReaderSize(p.conn, cli.ReaderBuffsize)
	for {
		msg := protocol.NewMessage()
		if p.opts.IdleTimeout > 0 {
			p.conn.SetReadDeadline(time.Now().Add(p.opts.IdleTimeout))
		}
		if err := msg.Decode(reader); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			p.shutdown(err)
			return
		}
		p.key.plugins.DoClientAfterDecode(msg)
		if msg.MessageType() == protocol.Request && !msg.IsHeartbeat() && msg.IsOneway() {
			if handler := p.opts.NilCallServerMessageHandler; handler != nil {
				handler(msg)
			}
			continue
		}
		if call := p.take(msg.Seq()); call != nil {
			// A canceled waiter may already have left. Only this reader can
			// touch the private reply until the buffered send completes.
			call.done <- response{metadata: msg.Metadata, err: decodeReply(msg, call.reply)}
		}
	}
}

func decodeReply(msg *protocol.Message, reply any) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = cli.NewServiceError(fmt.Sprintf("rpcx: decode response: %v", v))
		}
	}()
	if msg.MessageStatusType() == protocol.Error {
		reason := msg.Metadata[protocol.ServiceError]
		if cli.ClientErrorFunc != nil {
			return cli.ClientErrorFunc(msg, reason)
		}
		return cli.NewServiceError(reason)
	}
	if len(msg.Payload) == 0 {
		return nil
	}
	decoder := share.Codecs[msg.SerializeType()]
	if decoder == nil {
		return cli.NewServiceError(cli.ErrUnsupportedCodec.Error())
	}
	if _, generated := reply.(msgp.Unmarshaler); !generated && msg.SerializeType() == protocol.MsgPack && defaultMsgpack(decoder) {
		err = msgpack.Unmarshal(msg.Payload, reply)
	} else {
		err = decoder.Decode(msg.Payload, reply)
	}
	if err != nil {
		// Never retry an operation after receiving its response.
		return cli.NewServiceError(err.Error())
	}
	return nil
}

func refreshTimeout(ctx context.Context, msg *protocol.Message) {
	if deadline, ok := ctx.Deadline(); ok {
		if msg.Metadata == nil {
			msg.Metadata = make(map[string]string)
		}
		msg.Metadata[share.ServerTimeout] = strconv.FormatInt(max(0, time.Until(deadline).Milliseconds()), 10)
	} else {
		delete(msg.Metadata, share.ServerTimeout)
	}
}

// Only the current writer may set or interrupt the connection's write
// deadline. Queued callers can leave without touching the live stream.
func (p *peer) write(ctx context.Context, msg *protocol.Message) error {
	select {
	case <-p.done:
		return cli.ErrShutdown
	case <-ctx.Done():
		return ctx.Err()
	case p.writer <- struct{}{}:
	}
	if p.closed.Load() || p.writeFailed.Load() {
		<-p.writer
		return cli.ErrShutdown
	}
	err, failed := p.writeFrame(ctx, msg)
	if failed {
		p.writeFailed.Store(true)
		p.retire()
	}
	<-p.writer
	if failed {
		// Do not discard responses to earlier frames on a half-closed TCP
		// socket. A stalled writer, however, must release the entire stream.
		var e net.Error
		if errors.As(err, &e) && e.Timeout() {
			p.shutdown(err)
		}
	}
	return err
}

func (p *peer) writeFrame(ctx context.Context, msg *protocol.Message) (error, bool) {
	if err := ctx.Err(); err != nil {
		return err, false
	}
	refreshTimeout(ctx, msg)
	var (
		n        int
		err      error
		started  bool
		stop     func() bool
		data     = msg.EncodeSlicePointer()
		deadline = time.Now().Add(defaultTimeout)
	)
	defer protocol.PutData(data)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := p.conn.SetWriteDeadline(deadline); err != nil {
		return err, true
	}
	// The writer token stays held until any cancellation callback has
	// finished. The next frame can safely reuse the same signal.
	if p.interrupted == nil {
		p.interrupted = make(chan struct{}, 1)
	}
	stop = context.AfterFunc(ctx, p.interruptWrite)
	err = ctx.Err()
	started = err == nil
	if started {
		n, err = p.conn.Write(*data)
		if err == nil && n != len(*data) {
			err = io.ErrShortWrite
		}
	}
	if !stop() {
		<-p.interrupted
	}
	// The next writer always installs its own deadline first.
	return err, started && err != nil
}

func (p *peer) interruptWrite() {
	p.conn.SetWriteDeadline(time.Now())
	p.interrupted <- struct{}{}
}

func (p *peer) heartbeat() {
	var (
		ticker  = time.NewTicker(p.opts.HeartbeatInterval)
		timeout = p.opts.MaxWaitForHeartbeat
	)
	defer ticker.Stop()
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	for {
		select {
		case <-p.done:
			return
		case now := <-ticker.C:
			var (
				reply int64
				msg   = protocol.NewMessage()
			)
			msg.SetSeq(p.seq.Add(1) - 1)
			msg.SetHeartbeat(true)
			msg.SetSerializeType(protocol.MsgPack)
			data, err := share.Codecs[protocol.MsgPack].Encode(now.UnixNano())
			if err == nil {
				msg.Payload = data
				err = p.key.plugins.DoClientBeforeEncode(msg)
			}
			if err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				err = p.exchange(ctx, msg, &reply).err
				cancel()
			}
			if err != nil {
				p.shutdown(err)
				return
			}
		}
	}
}
