package link

import (
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/crypto"
	"github.com/dobyte/due/v2/encoding"
	"github.com/dobyte/due/v2/internal/packetbuf"
	"github.com/dobyte/due/v2/packet"
)

// packMessage reserves headroom for both the packet and transport headers.
func packMessage(encoder *packetbuf.Encoder, codec encoding.Codec, encryptor crypto.Encryptor,
	message *Message, encrypt bool, headroom int,
) (buffer.Buffer, error) {
	if headroom > 0 && canPackInPlace(message.Data, encryptor, encrypt) {
		if appender, ok := codec.(encoding.Appender); ok {
			if packed, ok, err := encoder.TryPack(appender, message, headroom); ok || err != nil {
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
