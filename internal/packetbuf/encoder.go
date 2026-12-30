// Package packetbuf encodes messages directly into pooled packet buffers.
package packetbuf

import (
	"sync/atomic"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/encoding"
	"github.com/dobyte/due/v2/encoding/json"
	"github.com/dobyte/due/v2/encoding/proto"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/packet"
	pb "google.golang.org/protobuf/proto"
)

const (
	defaultMessageCapacity = 1024
	linkPacketCapacity     = 256
	clientPacketCapacity   = 128
	maxSizedBuffer         = 64 << 10
	jsonShrinkAfter        = 16
)

// Encoder shares bounded capacity hints across concurrent sends. Its zero value is ready to use.
// Each protobuf bit only requests an exact size check. Routes sharing the
// low 14 bits may do extra sizing but never evict one another's hints.
// JSON has no Size method. Each route has two candidate slots, both tagged
// with the full route so a collision never supplies another route's size.
type Encoder struct {
	proto [256]atomic.Uint64
	json  [2][256]atomic.Uint64
}

// TryPack encodes a structured payload with space for packet and transport headers.
// A false result means the codec was never called and the caller can use Marshal.
// If Append grows the slice, pack its output as segments without encoding twice.
func (h *Encoder) TryPack(appender encoding.Appender, message *cluster.Message,
	headroom int,
) (buffer.Buffer, bool, error) {
	initial := defaultMessageCapacity
	// Only the built-in codecs learn a larger grade after an overflow.
	if appender == json.DefaultCodec || appender == proto.DefaultCodec {
		initial = max(1, linkPacketCapacity-headroom)
	}
	return h.tryPack(appender, message, headroom, initial)
}

// TryPackClient starts with a small packet grade, including the header. Each
// queued client message retains its entire backing array until the write drains.
func (h *Encoder) TryPackClient(appender encoding.Appender, message *cluster.Message) (buffer.Buffer, bool, error) {
	headroom := packet.MessageBufferHeadroom()
	return h.tryPack(appender, message, headroom, max(1, clientPacketCapacity-headroom))
}

func (h *Encoder) tryPack(appender encoding.Appender, message *cluster.Message, headroom, initial int) (buffer.Buffer, bool, error) {
	if headroom <= 0 {
		return nil, false, nil
	}
	var (
		dst     []byte
		slot    *atomic.Uint64
		hint    uint64
		payload *buffer.Bytes
		route   = uint32(message.Route)
		size    = initial
	)
	if appender == proto.DefaultCodec {
		if h.proto[uint8(route)].Load()&protoSizeBit(route) != 0 {
			size = protobufSize(message.Data, headroom)
		}
	} else {
		if s, ok := message.Data.(string); ok {
			size = max(size, len(s)+2)
		}
		if appender == json.DefaultCodec {
			slot, hint = h.jsonSlot(route)
			if uint32(hint>>32) == route && int(uint16(hint)) <= maxSizedBuffer-headroom {
				size = max(size, int(uint16(hint)))
			}
		}
	}
	payload = buffer.MallocBytesWithHeadroom(headroom, size)
	if payload == nil {
		return nil, false, nil
	}

	dst = payload.Bytes()[:0]
	encoded, err := appender.Append(dst, message.Data)
	if err != nil {
		payload.Release()
		return nil, true, err
	}

	// A longer result cannot alias the full-capacity destination. Only in
	// this case can we release the original allocation before packing.
	if len(encoded) > cap(dst) {
		payload.Release()

		packed, err := packet.PackMessage(message.Route, message.Seq, encoded)
		if err == nil && len(encoded) <= maxSizedBuffer-headroom {
			switch appender {
			case proto.DefaultCodec:
				h.proto[uint8(route)].Or(protoSizeBit(route))
			case json.DefaultCodec:
				// Do not overwrite a newer observation made while encoding.
				slot.CompareAndSwap(hint, uint64(route)<<32|uint64(len(encoded)))
			}
		}

		return packed, true, err
	}

	if !payload.Resize(len(encoded)) {
		payload.Release()
		return nil, true, errors.ErrMessageTooLarge
	}

	// A custom appender may return a shifted view into dst. Copying back
	// into the owned payload is safe even when the two slices overlap.
	if !sameBuffer(dst, encoded) {
		copy(payload.Bytes(), encoded)
	}

	packed, err := packet.PackMessageBuffer(message.Route, message.Seq, payload)
	if err != nil {
		payload.Release()
		return nil, true, err
	}

	if hint != 0 && uint32(hint>>32) == route {
		adjustJSONSize(slot, route, hint, len(encoded), initial)
	}
	return packed, true, nil
}

func protoSizeBit(route uint32) uint64 {
	return 1 << ((route >> 8) & 63)
}

func protobufSize(data any, headroom int) int {
	if msg, ok := data.(pb.Message); ok {
		if n := pb.Size(msg); n <= maxSizedBuffer-headroom {
			return n
		}
	}

	return defaultMessageCapacity
}

// Mix higher route bytes into the alternate index for routes spaced 256
// apart. Check the alternate even if the primary has since shrunk to zero.
func (h *Encoder) jsonSlot(route uint32) (*atomic.Uint64, uint64) {
	var (
		first = &h.json[0][uint8(route)]
		a     = first.Load()
	)
	if a != 0 && uint32(a>>32) == route {
		return first, a
	}
	var (
		second = &h.json[1][uint8(route^route>>8^route>>16^route>>24)]
		b      = second.Load()
	)
	if a == 0 && (b == 0 || uint32(b>>32) != route) {
		return first, a
	}
	return second, b
}

// A JSON hint holds the route (32 bits), consecutive small packets (16 bits)
// and payload length (16 bits). Positive headroom keeps the length below 64 KiB.
// Never let a late completion overwrite a new route or a larger estimate.
func adjustJSONSize(slot *atomic.Uint64, route uint32, hint uint64, size, initial int) {
	var (
		next  = hint
		small = uint16(hint >> 16)
	)
	if size <= int(uint16(hint))/2 {
		next += 1 << 16
		if small+1 >= jsonShrinkAfter {
			next = 0
			if size > initial {
				next = uint64(route)<<32 | uint64(size)
			}
		}
	} else if small != 0 {
		next = uint64(route)<<32 | uint64(uint16(hint))
	} else {
		return
	}
	slot.CompareAndSwap(hint, next)
}

// sameBuffer reports whether encoded begins at the start of dst.
func sameBuffer(dst, encoded []byte) bool {
	if len(encoded) == 0 {
		return true
	}

	if cap(dst) == 0 {
		return false
	}

	return &encoded[0] == &dst[:1][0]
}
