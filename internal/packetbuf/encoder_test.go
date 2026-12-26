package packetbuf

import (
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/packet"
)

type countingAppender struct {
	calls int
	err   error
}

func (c *countingAppender) Append(dst []byte, _ any) ([]byte, error) {
	c.calls++
	return append(dst, make([]byte, 3000)...), c.err
}

func TestTryPackFallback(t *testing.T) {
	var (
		encoder Encoder
		codec   countingAppender
		msg     = &cluster.Message{Route: 1, Data: "hello"}
	)
	if buf, ok, err := encoder.TryPack(&codec, msg, 0); buf != nil || ok || err != nil || codec.calls != 0 {
		t.Fatal("fallback must precede encoding")
	}
	buf, ok, err := encoder.TryPack(&codec, msg, packet.MessageBufferHeadroom())
	if err != nil || !ok || codec.calls != 1 {
		t.Fatal("expanded encoding was not reused", err)
	}
	buf.Release()
	codec.err = errors.ErrInvalidArgument
	if buf, ok, err := encoder.TryPack(&codec, msg, packet.MessageBufferHeadroom()); buf != nil || !ok || err != codec.err || codec.calls != 2 {
		t.Fatal("encoding error must not request a retry")
	}
}

type shiftedAppender struct{}

func (shiftedAppender) Append(dst []byte, _ any) ([]byte, error) {
	return append(dst, '_', 'a', 'b', 'c')[1:], nil
}

func TestShiftedPayloadRemainsOwned(t *testing.T) {
	var encoder Encoder
	buf, ok, err := encoder.TryPack(shiftedAppender{}, &cluster.Message{Route: 1, Data: "abc"}, packet.MessageBufferHeadroom())
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	defer buf.Release()
	if _, ok := buf.(*buffer.Bytes); !ok {
		t.Fatal("shifted view must remain owned by the packet")
	}
	_, _, raw, err := packet.ExtractMessage(buf)
	if err != nil || string(raw) != "abc" {
		t.Fatal("wrong shifted payload", string(raw), err)
	}
}
