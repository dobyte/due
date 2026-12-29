package protocol

import (
	"encoding/binary"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
)

const subscriptionReqBytes = def.MinFrameSize + def.B8 + def.B16

// EncodeSubscribeReq encodes a subscribe request (at most 65535 targets per call).
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {session kind + count + targets + channel}
func EncodeSubscribeReq(seq uint64, kind cluster.Session, targets []int64, channel string) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeSubscribeReqFrame(seq, kind, targets, channel))
}

// EncodeSubscribeReqFrame encodes a single-segment request for direct writes.
func EncodeSubscribeReqFrame(seq uint64, kind cluster.Session, targets []int64, channel string) *buffer.Writer {
	return encodeSubscriptionFrame(route.Subscribe, seq, kind, targets, channel)
}

// DecodeSubscribeReq decodes a subscribe request.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {session kind + count + targets + channel}
func DecodeSubscribeReq(buf buffer.Buffer) (kind cluster.Session, targets []int64, channel string, err error) {
	var d TargetDecoder
	return d.DecodeSubscriptionReq(buf)
}

// EncodeSubscribeRes encodes a subscribe response.
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {code}
func EncodeSubscribeRes(seq uint64, code uint16) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeSubscribeResFrame(seq, code))
}

// EncodeSubscribeResFrame encodes a complete single-segment response for direct writes.
func EncodeSubscribeResFrame(seq uint64, code uint16) *buffer.Writer {
	return encodeResponseFrame(route.Subscribe, seq, code)
}

// DecodeSubscribeRes decodes a subscribe response.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {code}
func DecodeSubscribeRes(buf buffer.Buffer) (uint16, error) {
	if buf.Len() != def.CodeBytes {
		return 0, errors.ErrInvalidMessage
	}

	return binary.BigEndian.Uint16(buf.Bytes()), nil
}

// Subscribe and Unsubscribe share the same request layout.
func encodeSubscriptionFrame(command uint8, seq uint64, kind cluster.Session, targets []int64, channel string) *buffer.Writer {
	var (
		size   = subscriptionReqBytes + len(targets)*def.B64 + len(channel)
		writer = buffer.MallocWriter(size)
	)
	writer.WriteUint32s(binary.BigEndian, uint32(size-def.SizeBytes))
	writer.WriteUint8s(def.DataBit)
	writer.WriteUint8s(command)
	writer.WriteUint64s(binary.BigEndian, seq)
	writer.WriteUint8s(uint8(kind))
	writer.WriteUint16s(binary.BigEndian, uint16(len(targets)))
	writer.WriteInt64s(binary.BigEndian, targets...)
	writer.WriteString(channel)
	return writer
}
