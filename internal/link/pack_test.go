package link

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/encoding/json"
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
				{0, 4096, true},       // Learning route 256 must not evict route 0.
				{1 << 14, 4096, true}, // Shared bit, independent size and header.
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
				} else if ok && test.size < 10 && buf.Cap() > 1024 {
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

func TestJSONSizeHints(t *testing.T) {
	var (
		warm   int
		check  func(int32, *benchPayload, bool) int
		linker = &GateLinker{opts: baseLinkOptions()}
		small  = &benchPayload{Message: "small"}
		large  = &benchPayload{Message: strings.Repeat("a", 4096)}
	)
	check = func(route int32, data *benchPayload, pooled bool) int {
		t.Helper()
		raw, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		buf, err := linker.PackMessage(&Message{Route: route, Seq: 7, Data: data}, true)
		if err != nil {
			t.Fatal(err)
		}
		defer buf.Release()
		got, seq, body, err := packet.ExtractMessage(buf)
		if err != nil || got != route || seq != 7 || !bytes.Equal(raw, body) {
			t.Fatal("wrong JSON packet", got, seq, err)
		}
		b, ok := buf.(*buffer.Bytes)
		if ok != pooled {
			t.Fatalf("unexpected buffer %T on route %d", buf, route)
		}
		if ok {
			return b.Cap()
		}
		return 0
	}
	check(-1, large, false)
	warm = check(-1, large, true)
	if check(255, small, true) >= warm {
		t.Fatal("a colliding route borrowed the wrong size")
	}
	check(255, large, false)
	check(511, large, false)
	for range 4 {
		check(-1, large, true)
		check(255, large, true)
		check(511, large, true)
	}
	for range 16 - 1 {
		check(-1, small, true)
	}
	check(-1, large, true)
	for range 16 {
		check(-1, small, true)
	}
	if check(-1, small, true) >= warm {
		t.Fatal("large buffer grade was not retired")
	}
	// The primary is now empty. Its alternate must remain reachable and
	// independently shrink after a run of small messages.
	check(255, large, true)
	for range 16 {
		check(255, small, true)
	}
	if check(255, small, true) != 256 {
		t.Fatal("alternate did not return to the small packet grade")
	}
	check(511, large, true)
	check(0, large, false)
	check(0, large, true)
	if _, err := linker.PackMessage(&Message{Route: 1, Data: &benchPayload{Message: strings.Repeat("a", 5000)}}, true); !errors.Is(err, errors.ErrMessageTooLarge) {
		t.Fatal("oversized packet accepted", err)
	}
	// A rejected payload must not warm the next large packet on the same route.
	check(1, large, false)
}

func TestLinkPacketGrades(t *testing.T) {
	for _, name := range []string{"gate", "node"} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				size  int
				grade int
			}{{64, 256}, {512, 1024}, {1024, 2048}} {
				for _, protobuf := range []bool{false, true} {
					var (
						opts = baseLinkOptions()
						msg  = &Message{Route: 1, Data: &benchPayload{Message: strings.Repeat("x", tc.size)}}
						pack = (&GateLinker{opts: opts}).PackMessage
					)
					if protobuf {
						opts.Codec = proto.DefaultCodec
						msg.Data = wrapperspb.Bytes(make([]byte, tc.size))
					}
					if name == "node" {
						pack = (&NodeLinker{opts: opts}).PackMessage
					}
					for i := range 2 {
						buf, err := pack(msg, true)
						if err != nil {
							t.Fatal(err)
						}
						if i == 1 || tc.size == 64 {
							if b, ok := buf.(*buffer.Bytes); !ok || b.Cap() != tc.grade {
								t.Errorf("codec %s, size %d, attempt %d: expected grade %d, got %T", opts.Codec.Name(), tc.size, i, tc.grade, buf)
							}
						}
						buf.Release()
					}
				}
			}
		})
	}
}

func TestConcurrentJSONSizeHints(t *testing.T) {
	var (
		wg sync.WaitGroup
		l  = &NodeLinker{opts: baseLinkOptions()}
	)
	for i := range 8 {
		wg.Go(func() {
			var (
				small = &benchPayload{Message: "x"}
				large = &benchPayload{Message: strings.Repeat("x", 3000+i*100)}
				m     = &Message{Route: int32(i % 2 * 256)}
			)
			for j := range 100 {
				m.Data = small
				if j%3 == 0 {
					m.Data = large
				}
				buf, err := l.PackMessage(m, false)
				if err != nil {
					t.Error(err)
					return
				}
				route, _, _, err := packet.ExtractMessage(buf)
				buf.Release()
				if err != nil || route != m.Route {
					t.Error("corrupt JSON route", route, err)
					return
				}
			}
		})
	}
	wg.Wait()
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
