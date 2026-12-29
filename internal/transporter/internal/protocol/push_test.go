package protocol_test

import (
	"bytes"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/internal/transporter/internal/codes"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
	"github.com/dobyte/due/v2/packet"
)

func TestEncodePushReqBuffer(t *testing.T) {
	payload := []byte("hello world")

	want := protocol.EncodePushReq(1, cluster.User, 3, true, buffer.NewBytes(append([]byte(nil), payload...)))
	defer want.Release()
	wantBytes := want.Bytes()

	message := buffer.MallocBytesWithHeadroom(protocol.PushReqHeadroom(), len(payload))
	if message == nil {
		t.Fatal("MallocBytesWithHeadroom returned nil")
	}
	defer message.Release()

	copy(message.Bytes(), payload)

	got := protocol.EncodePushReqBuffer(1, cluster.User, 3, true, message)
	if got != message {
		t.Fatal("expect the pooled buffer to be reused in place")
	}
	if nodes := got.Nodes(); nodes != 1 {
		t.Fatalf("Nodes() = %d, want 1", nodes)
	}
	if !bytes.Equal(got.Bytes(), wantBytes) {
		t.Errorf("frame = %v, want %v", got.Bytes(), wantBytes)
	}

	data := buffer.NewBytes(got.Bytes()[def.SizeBytes+def.HeaderBytes+def.RouteBytes+def.SeqBytes:])
	kind, target, disconnect, messageData, err := protocol.DecodePushReq(data)
	if err != nil {
		t.Fatalf("DecodePushReq failed: %v", err)
	}
	if kind != cluster.User || target != 3 || !disconnect {
		t.Errorf("kind/target/disconnect = %v/%d/%v, want user/3/true", kind, target, disconnect)
	}
	if !bytes.Equal(messageData.Bytes(), payload) {
		t.Errorf("payload = %q, want %q", messageData.Bytes(), payload)
	}
}

func TestEncodePushReqBufferFallback(t *testing.T) {
	payload := []byte("hello world")

	want := protocol.EncodePushReq(1, cluster.User, 3, true, buffer.NewBytes(append([]byte(nil), payload...)))
	defer want.Release()
	wantBytes := want.Bytes()

	message := buffer.MallocBytes(len(payload))
	if message == nil {
		t.Fatal("MallocBytes returned nil")
	}
	copy(message.Bytes(), payload)

	got := protocol.EncodePushReqBuffer(1, cluster.User, 3, true, message)
	defer got.Release()

	if _, ok := got.(*buffer.NocopyBuffer); !ok {
		t.Errorf("expect a segmented buffer without headroom, got %T", got)
	}
	if !bytes.Equal(got.Bytes(), wantBytes) {
		t.Errorf("frame = %v, want %v", got.Bytes(), wantBytes)
	}
}

// BenchmarkEncodePushReq measures the segmented push encoding.
func BenchmarkEncodePushReq(b *testing.B) {
	payload := make([]byte, 1024)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		req := protocol.EncodePushReq(1, cluster.User, 3, false, buffer.MallocBytes(len(payload)))
		req.Release()
	}
}

// BenchmarkEncodePushReqBuffer measures the in-place push encoding.
func BenchmarkEncodePushReqBuffer(b *testing.B) {
	payload := make([]byte, 1024)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		message := buffer.MallocBytesWithHeadroom(protocol.PushReqHeadroom(), len(payload))
		protocol.EncodePushReqBuffer(1, cluster.User, 3, false, message).Release()
	}
}

func TestEncodePushReq(t *testing.T) {
	message, err := packet.PackMessage(1, 2, []byte("hello world"))
	if err != nil {
		t.Fatal(err)
	}

	buf := protocol.EncodePushReq(1, cluster.User, 3, true, buffer.NewNocopyBuffer(message))

	t.Log(buf.Bytes())
}

func TestDecodePushReq(t *testing.T) {
	message, err := packet.PackMessage(1, 2, []byte("hello world"))
	if err != nil {
		t.Fatal(err)
	}

	req := protocol.EncodePushReq(1, cluster.User, 3, true, buffer.NewNocopyBuffer(message))
	buf := buffer.NewBytes(req.Bytes()[def.SizeBytes+def.HeaderBytes+def.RouteBytes+def.SeqBytes:])
	defer req.Release()

	kind, target, disconnect, data, err := protocol.DecodePushReq(buf)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("kind: %v", kind)
	t.Logf("target: %v", target)
	t.Logf("disconnect: %v", disconnect)
	t.Logf("message: %v", string(data.Bytes()))
}

func TestEncodePushRes(t *testing.T) {
	buffer := protocol.EncodePushRes(1, codes.OK)

	t.Log(buffer.Bytes())
}

func TestDecodePushRes(t *testing.T) {
	req := protocol.EncodePushRes(1, codes.OK)
	buf := buffer.NewBytes(req.Bytes()[def.SizeBytes+def.HeaderBytes+def.RouteBytes+def.SeqBytes:])
	defer req.Release()

	code, err := protocol.DecodePushRes(buf)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("code: %v", code)
}

func TestPushFrameSharedViews(t *testing.T) {
	var (
		payload = []byte("shared")
		body    = buffer.MallocBytesWithHeadroom(protocol.PushReqHeadroom(), len(payload))
	)
	copy(body.Bytes(), payload)
	body.Delay(2)
	var (
		first  = protocol.EncodePushFrame(0, cluster.Conn, 1, false, body)
		second = protocol.EncodePushFrame(42, cluster.User, -7, true, body)
		want   = protocol.EncodePushReq(42, cluster.User, -7, true, buffer.NewBytes(payload))
	)
	defer want.Release()
	if first.Nodes() != 2 || second.Nodes() != 2 || !bytes.Equal(second.Bytes(), want.Bytes()) {
		t.Fatal("unexpected shared frame")
	}
	if first.VisitBytes(func([]byte) bool { return false }) {
		t.Fatal("ignored early stop")
	}
	first.Delay(2)
	first.Release()
	for _, n := range []int{1, protocol.PushReqHeadroom() - 1, 1, len(payload) - 1} {
		before := first.Bytes()
		if first.Slide(-1) || first.Slide(first.Len()+1) || !first.Slide(n) {
			t.Fatal("invalid slide result")
		}
		var (
			parts int
			data  []byte
		)
		first.VisitBytes(func(p []byte) bool {
			parts++
			data = append(data, p...)
			return true
		})
		if first.Nodes() != parts || first.Len() != len(data) || !bytes.Equal(data, before[n:]) || !bytes.Equal(data, first.Bytes()) {
			t.Fatalf("wrong view after sliding %d bytes", n)
		}
	}
	first.Release()
	if !bytes.Equal(body.Bytes(), payload) || !bytes.Equal(second.Bytes(), want.Bytes()) {
		t.Fatal("mutated another recipient's payload")
	}
	second.Release()
	if body.Len() != 0 {
		t.Fatal("payload retained after last release")
	}
}

func TestConcurrentPushFrames(t *testing.T) {
	const targets = 128
	var (
		wg      sync.WaitGroup
		payload = []byte("shared across targets")
		body    = buffer.MallocBytesWithHeadroom(protocol.PushReqHeadroom(), len(payload))
	)
	copy(body.Bytes(), payload)
	// Keep the final reference for a retry after all concurrent writes finish.
	body.Delay(targets + 1)
	for i := range targets {
		wg.Go(func() {
			var (
				disconnect = i%2 != 0
				frame      = protocol.EncodePushFrame(uint64(i), cluster.User, int64(i), disconnect, body)
				want       = protocol.EncodePushReq(uint64(i), cluster.User, int64(i), disconnect, buffer.NewBytes(payload))
			)
			if !bytes.Equal(frame.Bytes(), want.Bytes()) {
				t.Errorf("frame %d changed", i)
			}
			frame.Release()
			want.Release()
		})
	}
	wg.Wait()
	if !bytes.Equal(body.Bytes(), payload) {
		t.Fatal("retry lost payload")
	}
	retry := protocol.EncodePushFrame(200, cluster.User, 7, false, body)
	if retry != body {
		t.Fatal("exclusive retry did not use reserved headroom")
	}
	retry.Release()
}

func BenchmarkSharedPushFrame(b *testing.B) {
	for _, pooled := range []bool{false, true} {
		name := "segmented"
		if pooled {
			name = "pooled"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				body := buffer.MallocBytesWithHeadroom(protocol.PushReqHeadroom(), 64)
				body.Delay(2)
				if pooled {
					protocol.EncodePushFrame(1, cluster.User, 3, false, body).Release()
				} else {
					protocol.EncodePushReqBuffer(1, cluster.User, 3, false, body).Release()
				}
				body.Release()
			}
		})
	}
}
