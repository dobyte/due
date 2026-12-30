package protocol_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
)

func TestFanoutFrameWire(t *testing.T) {
	payload := []byte("packet")
	for _, channel := range []string{"", "room", "频道", strings.Repeat("x", 255)} {
		for _, disconnect := range []bool{false, true} {
			for _, space := range []int{0, protocol.PushReqHeadroom(), 300} {
				for _, publish := range []bool{false, true} {
					var (
						frame buffer.Buffer
						want  *buffer.NocopyBuffer
						body  = buffer.MallocBytesWithHeadroom(space, len(payload))
					)
					copy(body.Bytes(), payload)
					if publish {
						frame = protocol.EncodePublishFrame(channel, disconnect, body)
						want = protocol.EncodePublishReq(0, channel, disconnect, buffer.NewBytes(payload))
					} else {
						frame = protocol.EncodeBroadcastFrame(cluster.User, disconnect, body)
						want = protocol.EncodeBroadcastReq(0, cluster.User, disconnect, buffer.NewBytes(payload))
					}
					if frame == nil || !bytes.Equal(frame.Bytes(), want.Bytes()) {
						t.Fatalf("wire mismatch for publish=%v, channel bytes=%d, headroom=%d", publish, len(channel), space)
					}
					if (frame == body) != (space >= want.Len()-len(payload)) {
						t.Fatal("incorrect choice of in-place or segmented frame")
					}
					frame.Delay(2)
					frame.Release()
					if !bytes.Equal(frame.Bytes(), want.Bytes()) {
						t.Fatal("first release changed the remaining frame")
					}
					frame.Release()
					want.Release()
				}
			}
		}
	}
}

func TestFanoutFrameSharedPayload(t *testing.T) {
	body := buffer.MallocBytesWithHeadroom(32, 3)
	copy(body.Bytes(), "abc")
	defer body.Release()
	if frame := protocol.EncodePublishFrame(strings.Repeat("x", 256), false, body); frame != nil || string(body.Bytes()) != "abc" {
		t.Fatal("oversized channel took ownership of the payload")
	}
	body.Delay(2)
	frame := protocol.EncodeBroadcastFrame(cluster.Conn, false, body)
	if frame == body {
		t.Fatal("prepended to shared payload")
	}
	frame.Release()
	if string(body.Bytes()) != "abc" {
		t.Fatal("released another owner's payload")
	}
}
