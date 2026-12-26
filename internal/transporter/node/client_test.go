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
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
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
