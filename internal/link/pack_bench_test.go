package link

import (
	"context"
	"strings"
	"testing"

	"github.com/dobyte/due/v2/encoding/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type benchPayload struct {
	Message string `json:"message"`
	SentAt  int64  `json:"sentAt"`
}

func BenchmarkJSONCollidingRoutes(b *testing.B) {
	var (
		l   = &GateLinker{opts: baseLinkOptions()}
		msg = &Message{Route: 1, Data: &benchPayload{Message: strings.Repeat("x", 4096)}}
	)
	b.ReportAllocs()
	for b.Loop() {
		msg.Route ^= 256
		buf, err := l.PackMessage(msg, true)
		if err != nil {
			b.Fatal(err)
		}
		buf.Release()
	}
}

// Exercise both fixed payloads and a single route that alternates buffer grades.
func BenchmarkProtobufPack(b *testing.B) {
	for _, test := range []struct {
		name  string
		every int
	}{
		{"small", 0},
		{"4KiB", 1},
		{"10pctLarge", 10},
		{"alternatingRoutes", 1},
	} {
		b.Run(test.name, func(b *testing.B) {
			var (
				i         int
				linker    = &GateLinker{opts: &Options{Codec: proto.DefaultCodec}}
				small     = &Message{Route: 1, Seq: 1, Data: wrapperspb.Bytes(make([]byte, 8))}
				large     = &Message{Route: 1, Seq: 1, Data: wrapperspb.Bytes(make([]byte, 4096))}
				alternate = test.name == "alternatingRoutes"
			)
			b.ReportAllocs()
			for b.Loop() {
				msg := small
				i++
				if i == test.every {
					msg = large
					if alternate {
						msg.Route ^= 256
					}
					i = 0
				}
				buf, err := linker.PackMessage(msg, true)
				if err != nil {
					b.Fatal(err)
				}
				buf.Release()
			}
		})
	}
}

// BenchmarkGateLinkerPackMessage measures the JSON pack path for a typical business payload.
func BenchmarkGateLinkerPackMessage(b *testing.B) {
	linker := NewGateLinker(context.Background(), baseLinkOptions())
	defer linker.Close()

	tests := []struct {
		name string
		size int
	}{
		{name: "small", size: 8},
		{name: "1KB", size: 1024},
		{name: "4KB", size: 4 * 1024},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			message := &Message{
				Route: 1,
				Seq:   1,
				Data: &benchPayload{
					Message: strings.Repeat("x", tt.size),
					SentAt:  1234567890,
				},
			}

			b.ReportAllocs()
			b.ResetTimer()

			for b.Loop() {
				buf, err := linker.PackMessage(message, true)
				if err != nil {
					b.Fatalf("PackMessage failed: %v", err)
				}

				buf.Release()
			}
		})
	}
}
