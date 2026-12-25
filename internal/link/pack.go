package link

import (
	"sync/atomic"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/crypto"
	"github.com/dobyte/due/v2/encoding"
	"github.com/dobyte/due/v2/encoding/proto"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/packet"
	pb "google.golang.org/protobuf/proto"
)

const (
	defaultMessageCapacity = 1024
	maxSizedBuffer         = 64 << 10
)

// Each linker remembers routes that outgrew the default buffer, not their
// largest payload. A collision only evicts a hint. Zero denotes an empty slot.
type sizeHints [256]atomic.Uint64

// packMessage packs a message, encoding directly into a pooled buffer when possible. extraHeadroom
// reserves space for a transport header prepended after the message packet header.
func (h *sizeHints) packMessage(codec encoding.Codec, encryptor crypto.Encryptor,
	message *Message, encrypt bool, extraHeadroom int,
) (buffer.Buffer, error) {
	headroom := packet.MessageBufferHeadroom() + extraHeadroom

	if headroom > 0 && canPackInPlace(message.Data, encryptor, encrypt) {
		if appender, ok := codec.(encoding.Appender); ok {
			if packed, ok, err := h.packMessageInPlace(appender, message, headroom); ok || err != nil {
				return packed, err
			}
		}
	}

	data, err := packBuffer(codec, encryptor, message.Data, encrypt)
	if err != nil {
		return nil, err
	}

	return packet.PackMessage(message.Route, message.Seq, data)
}

// canPackInPlace reports whether the payload can be encoded into a pooled buffer with headroom.
func canPackInPlace(data any, encryptor crypto.Encryptor, encrypt bool) bool {
	if data == nil || (encrypt && encryptor != nil) {
		return false
	}

	_, isBytes := data.([]byte)

	return !isBytes
}

// packMessageInPlace encodes into a pooled buffer. If Append grows the slice,
// pack the existing encoding as segments without invoking the codec again.
func (h *sizeHints) packMessageInPlace(appender encoding.Appender, message *Message,
	headroom int,
) (buffer.Buffer, bool, error) {
	var (
		dst     []byte
		slot    = &h[uint8(message.Route)]
		key     = uint64(uint32(message.Route)) + 1
		size    = estimatePayloadSize(message.Data, headroom, appender == proto.DefaultCodec && slot.Load() == key)
		payload = buffer.MallocBytesWithHeadroom(headroom, size)
	)
	if payload == nil {
		return nil, false, nil
	}

	dst = payload.Bytes()[:0]
	encoded, err := appender.Append(dst, message.Data)
	if err != nil {
		payload.Release()
		return nil, true, err
	}

	if len(encoded) > cap(dst) || !sameBuffer(dst, encoded) {
		payload.Release()

		packed, err := packet.PackMessage(message.Route, message.Seq, encoded)
		if err == nil && appender == proto.DefaultCodec && len(encoded) > cap(dst) &&
			len(encoded) <= maxSizedBuffer-headroom {
			slot.Store(key)
		}

		return packed, true, err
	}

	if !payload.Resize(len(encoded)) {
		payload.Release()
		return nil, true, errors.ErrMessageTooLarge
	}

	packed, err := packet.PackMessageBuffer(message.Route, message.Seq, payload)
	if err != nil {
		payload.Release()
		return nil, true, err
	}

	return packed, true, nil
}

// estimatePayloadSize returns the capacity hint used to select the pooled buffer grade.
func estimatePayloadSize(data any, headroom int, measureProto bool) int {
	if measureProto {
		if msg, ok := data.(pb.Message); ok {
			if n := pb.Size(msg); n <= maxSizedBuffer-headroom {
				return n
			}
		}
	}
	if s, ok := data.(string); ok {
		return max(len(s)+2, defaultMessageCapacity)
	}

	return defaultMessageCapacity
}

// sameBuffer reports whether encoded still uses the backing array of dst.
func sameBuffer(dst, encoded []byte) bool {
	if len(encoded) == 0 {
		return true
	}

	if cap(dst) == 0 {
		return false
	}

	return &encoded[0] == &dst[:1][0]
}

// packBuffer encodes and optionally encrypts a payload without packing the header.
func packBuffer(codec encoding.Codec, encryptor crypto.Encryptor, message any, encrypt bool) ([]byte, error) {
	if message == nil {
		return nil, nil
	}

	if v, ok := message.([]byte); ok {
		return v, nil
	}

	data, err := codec.Marshal(message)
	if err != nil {
		return nil, err
	}

	if encrypt && encryptor != nil {
		return encryptor.Encrypt(data)
	}

	return data, nil
}
