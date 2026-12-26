package node_test

import (
	"bytes"
	"math"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/encoding/proto"
	"github.com/dobyte/due/v2/internal/link"
	"github.com/dobyte/due/v2/internal/packetbuf"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
	"github.com/dobyte/due/v2/packet"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

var idx uint64

func TestNewClient(t *testing.T) {
	atomic.AddUint64(&idx, math.MaxUint64)

	t.Log(atomic.AddUint64(&idx, 1))
	t.Log(atomic.AddUint64(&idx, 1))
}

func TestLinkerDeliverFrame(t *testing.T) {
	l := link.NewNodeLinker(t.Context(), &link.Options{Codec: proto.DefaultCodec})
	defer l.Close()
	for i, size := range []int{8, 4096, 4096} {
		msg, err := l.PackMessage(&link.Message{Route: 17, Seq: 3, Data: wrapperspb.Bytes(make([]byte, size))}, false)
		if err != nil {
			t.Fatal(err)
		}
		payload, ok := msg.(*buffer.Bytes)
		if !ok {
			msg.Release()
			if i != 1 {
				t.Fatal("small or warmed packet was not pooled")
			}
			continue
		}
		var (
			want = protocol.EncodeDeliverReq(0, 23, 42, buffer.NewBytes(bytes.Clone(msg.Bytes())))
			got  = protocol.EncodeDeliverReqBuffer(0, 23, 42, payload)
		)
		if got != payload || !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Error("in-place delivery changed the frame or allocated a wrapper", size)
		}
		got.Release()
		want.Release()
	}
}

func BenchmarkNodeDeliverFrame(b *testing.B) {
	for _, size := range []int{8, 4096} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			var (
				l   = link.NewNodeLinker(b.Context(), &link.Options{Codec: proto.DefaultCodec})
				msg = &link.Message{Route: 17, Seq: 3, Data: wrapperspb.Bytes(make([]byte, size))}
			)
			defer l.Close()
			b.ReportAllocs()
			for b.Loop() {
				buf, err := l.PackMessage(msg, false)
				if err != nil {
					b.Fatal(err)
				}
				if payload, ok := buf.(*buffer.Bytes); ok {
					protocol.EncodeDeliverReqBuffer(0, 23, 42, payload).Release()
				} else {
					protocol.EncodeDeliverReq(0, 23, 42, buf).Release()
				}
			}
		})
	}
}

// Rebuild a message after opening an AES-GCM envelope in a pooled buffer.
func TestDecryptedDeliverFrame(t *testing.T) {
	for _, size := range []int{0, 64, 80, 1024, 4096} {
		var (
			data     = bytes.Repeat([]byte{3}, size)
			sealed   = size + 25
			header   = packet.MessageBufferHeadroom()
			headroom = packetbuf.DeliverHeadroom(sealed)
			original = buffer.MallocBytesWithHeadroom(header, sealed)
			out      = buffer.MallocBytesWithHeadroom(headroom, sealed)
		)
		if out.Cap() != original.Cap() {
			t.Errorf("size %d: capacity %d, want %d", size, out.Cap(), original.Cap())
		}
		original.Release()
		copy(out.Bytes(), data)
		out.Truncate(size)
		packed, err := packet.PackMessageBuffer(10, 1, out)
		if err != nil {
			out.Release()
			t.Fatal(err)
		}
		if packed != out {
			packed.Release()
			t.Fatal("message header was not prepended")
		}
		msg, err := packet.PackMessage(10, 1, data)
		if err != nil {
			out.Release()
			t.Fatal(err)
		}
		var (
			want = protocol.EncodeDeliverReq(0, 55, 66, msg)
			got  = protocol.EncodeDeliverReqBuffer(0, 55, 66, out)
		)
		if (got == out) != (headroom > header) || !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Errorf("size %d: invalid frame or unexpected in-place encoding", size)
		}
		got.Release()
		want.Release()
	}
}
