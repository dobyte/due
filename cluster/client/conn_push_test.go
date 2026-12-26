package client

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/encoding"
	"github.com/dobyte/due/v2/encoding/json"
	"github.com/dobyte/due/v2/encoding/proto"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/packet"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestConnPushWire(t *testing.T) {
	for _, tc := range []struct {
		codec encoding.Codec
		data  any
	}{
		{proto.DefaultCodec, wrapperspb.Bytes(nil)},
		{proto.DefaultCodec, wrapperspb.Bytes(bytes.Repeat([]byte{42}, 4096))},
		{json.DefaultCodec, struct{ Text string }{strings.Repeat("a", 4096)}},
		{json.DefaultCodec, "<hello>\n世界"},
	} {
		var (
			client = NewClient(WithCodec(tc.codec))
			sink   = newTConn(1)
			msg    = &cluster.Message{Route: 23, Seq: 7, Data: tc.data}
		)
		t.Cleanup(client.cancel)
		raw, err := tc.codec.Marshal(tc.data)
		if err != nil {
			t.Fatal(err)
		}
		want, err := packet.PackMessage(msg.Route, msg.Seq, raw)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 2 {
			// A new connection must benefit from hints learned by the same client.
			var (
				got  buffer.Buffer
				conn = &Conn{client: client, conn: sink}
			)
			if err := conn.Push(msg); err != nil {
				t.Fatal(err)
			}
			got = <-sink.pushed
			if !bytes.Equal(got.Bytes(), want.Bytes()) {
				t.Errorf("%s packet differs", tc.codec.Name())
			}
			if _, ok := got.(*buffer.Bytes); i == 1 && !ok {
				t.Errorf("warmed packet uses %T", got)
			}
			got.Release()
		}
		want.Release()
	}
}

type marshalOnlyCodec struct{ encoding.Codec }

func (marshalOnlyCodec) Append([]byte, any) ([]byte, error) { panic("custom codec must use Marshal") }

type customPushPacker struct{ packet.Packer }

func (*customPushPacker) MessageBufferHeadroom() int { return 16 }
func (*customPushPacker) PackMessageBuffer(int32, int32, *buffer.Bytes) (buffer.Buffer, error) {
	panic("custom packer must use PackMessage")
}

func TestConnPushFallback(t *testing.T) {
	var (
		client = NewClient(WithCodec(marshalOnlyCodec{json.DefaultCodec}))
		sink   = newTConn(1)
		conn   = &Conn{client: client, conn: sink}
		msg    = &cluster.Message{Route: 1, Data: "message"}
	)
	t.Cleanup(client.cancel)
	if err := conn.Push(msg); err != nil {
		t.Fatal(err)
	}
	(<-sink.pushed).Release()
	client.opts.codec = json.DefaultCodec
	sink.pushErr = errors.ErrConnectionClosed
	if err := conn.Push(msg); !errors.Is(err, errors.ErrConnectionClosed) {
		t.Fatal(err)
	}
	sink.pushErr = nil
	client.opts.security = &securityOptions{}
	if err := conn.Push(msg); err == nil {
		t.Fatal("sent without an established session")
	}
	client.opts.security = nil
	client.opts.encryptor = &tEncryptor{encryptErr: errors.ErrInvalidArgument}
	if err := conn.Push(msg); !errors.Is(err, errors.ErrInvalidArgument) {
		t.Fatal("bypassed encryption", err)
	}
	client.opts.encryptor = nil
	if err := conn.Push(&cluster.Message{Route: 1, Data: make(chan int)}); err == nil {
		t.Fatal("expected JSON error")
	}
	if len(sink.pushed) != 0 {
		t.Fatal("failed message reached network")
	}
	defer packet.SetPacker(packet.GetPacker())
	packet.SetPacker(&customPushPacker{packet.GetPacker()})
	if err := conn.Push(msg); err != nil {
		t.Fatal(err)
	}
	(<-sink.pushed).Release()
}

func BenchmarkConnPush(b *testing.B) {
	for _, size := range []int{8, 256, 1024, 4096} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			var (
				client = NewClient(WithCodec(proto.DefaultCodec))
				conn   = &Conn{client: client, conn: &tConn{}}
				msg    = &cluster.Message{Seq: 1, Route: 1, Data: wrapperspb.Bytes(make([]byte, size))}
			)
			b.Cleanup(client.cancel)
			b.ReportAllocs()
			for b.Loop() {
				if err := conn.Push(msg); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestClientSmallQueue retains packets as a blocked writer would.
func TestClientSmallQueue(t *testing.T) {
	for _, tc := range []struct {
		codec encoding.Codec
		data  any
	}{
		{proto.DefaultCodec, wrapperspb.Bytes(make([]byte, 8))},
		{json.DefaultCodec, struct{ Text string }{"hello"}},
	} {
		var (
			client = NewClient(WithCodec(tc.codec))
			sink   = newTConn(1)
			conn   = &Conn{client: client, conn: sink}
			msg    = &cluster.Message{Route: 1, Data: tc.data}
		)
		t.Cleanup(client.cancel)
		for range cap(sink.pushed) {
			if err := conn.Push(msg); err != nil {
				t.Fatal(err)
			}
		}
		for range cap(sink.pushed) {
			buf := <-sink.pushed
			if b, ok := buf.(*buffer.Bytes); !ok || b.Cap() > 128 {
				t.Errorf("%s small packet retained a large allocation", tc.codec.Name())
			}
			buf.Release()
		}
	}
}
