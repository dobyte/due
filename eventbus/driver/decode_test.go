package driver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dobyte/due/v2/eventbus"
)

func TestDecodeString(t *testing.T) {
	for _, text := range []string{"", "奖励\n\"到账\"", "abc"} {
		raw, err := Encode("reward", "id", text, time.Unix(3, 4))
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		e, err := DecodeString(src)
		if err != nil || e.Topic != "reward" || e.ID != "id" || e.Timestamp.UnixNano() != 3_000_000_004 || e.Payload.String() != text {
			t.Fatal(e, err)
		}
		if text != "" {
			err = Invoke(t.Context(), func(_ context.Context, delivered *eventbus.Event) error {
				delivered.Payload.Bytes()[0] = 'X'
				return nil
			}, e)
			if err != nil || e.Payload.String() != text || src != string(raw) {
				t.Fatal("handler edited shared payload", err)
			}
		}
	}
	for _, raw := range []string{
		"null", "{",
		`{"id":"x","topic":"a","timestamp":1}`,
		`{"id":"x","topic":"a","timestamp":1,"payload":null}`,
		"{\"id\":\"\xff\",\"topic\":\"a\",\"timestamp\":1,\"payload\":\"\"}",
	} {
		if e, err := DecodeString(raw); err == nil || e != nil {
			t.Fatal("accepted invalid envelope", raw)
		}
	}
}

func BenchmarkDecodeText(b *testing.B) {
	for _, test := range []struct{ name, text string }{
		{"1KiB", strings.Repeat("x", 1024)},
		{"16KiB", strings.Repeat("x", 16384)},
		{"escaped", strings.Repeat(`{"value":1234},`, 64)},
	} {
		raw, err := Encode("order.paid", "id", test.text, time.Now())
		if err != nil {
			b.Fatal(err)
		}
		text := string(raw)
		b.Run(test.name+"/bytes", func(b *testing.B) {
			for b.Loop() {
				Decode([]byte(text))
			}
		})
		b.Run(test.name+"/string", func(b *testing.B) {
			for b.Loop() {
				DecodeString(text)
			}
		})
	}
}
