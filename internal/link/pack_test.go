package link

import (
	"bytes"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/encoding/proto"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/packet"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestProtobufSizeHints(t *testing.T) {
	for _, name := range []string{"gate", "node"} {
		t.Run(name, func(t *testing.T) {
			var (
				opts = &Options{Codec: proto.DefaultCodec}
				pack = (&GateLinker{opts: opts}).PackMessage
			)
			if name == "node" {
				pack = (&NodeLinker{opts: opts}).PackMessage
			}
			for _, test := range []struct {
				route  int32
				size   int
				pooled bool
			}{
				{0, 4096, false},
				{0, 4096, true},
				{0, 8, true},
				{0, 0, true},
				{0, 2048, true},
				{256, 4096, false}, // Same slot, different route.
				{256, 4096, true},
				{-1, 4096, false},
				{-1, 4096, true},
			} {
				var (
					data = wrapperspb.Bytes(bytes.Repeat([]byte{42}, test.size))
					msg  = &Message{Route: test.route, Seq: 7, Data: data}
				)
				raw, err := proto.Marshal(data)
				if err != nil {
					t.Fatal(err)
				}
				want, err := packet.PackMessage(msg.Route, msg.Seq, raw)
				if err != nil {
					t.Fatal(err)
				}
				got, err := pack(msg, true)
				if err != nil {
					want.Release()
					t.Fatal(err)
				}
				if !bytes.Equal(got.Bytes(), want.Bytes()) {
					t.Error("packet changed", test)
				}
				if buf, ok := got.(*buffer.Bytes); ok != test.pooled {
					t.Error("unexpected buffer type", test)
				} else if ok && test.size < 10 && buf.Cap() > defaultMessageCapacity {
					t.Error("small message retained the large buffer grade")
				}
				got.Release()
				want.Release()
			}
			if _, err := pack(&Message{Route: -1, Data: wrapperspb.Bytes(make([]byte, 5000))}, true); !errors.Is(err, errors.ErrMessageTooLarge) {
				t.Fatal("warmed route bypassed the packet size check", err)
			}
		})
	}
}

func TestConcurrentProtobufSizeHints(t *testing.T) {
	var (
		wg sync.WaitGroup
		l  = &GateLinker{opts: &Options{Codec: proto.DefaultCodec}}
	)
	for i := range 8 {
		wg.Go(func() {
			msg := &Message{Route: int32(i * 256), Data: wrapperspb.Bytes(make([]byte, 4096))}
			for range 100 {
				buf, err := l.PackMessage(msg, false)
				if err != nil {
					t.Error(err)
					return
				}
				route, _, _, err := packet.ExtractMessage(buf)
				buf.Release()
				if err != nil || route != msg.Route {
					t.Error("route collision corrupted packet", route, err)
					return
				}
			}
		})
	}
	wg.Wait()
}
