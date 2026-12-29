package protocol

import (
	"encoding/binary"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
)

const disconnectReqBytes = def.MinFrameSize + def.B8 + def.B64 + def.B8

// EncodeDisconnectReq encodes a disconnect request.
// Note that buf contains the full protocol.
// Protocol: {size + header + route + seq} + private section: {session kind + target + force}
func EncodeDisconnectReq(seq uint64, kind cluster.Session, target int64, force bool) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeDisconnectReqFrame(seq, kind, target, force))
}

// EncodeDisconnectReqFrame encodes a complete single-segment frame for direct writes.
func EncodeDisconnectReqFrame(seq uint64, kind cluster.Session, target int64, force bool) *buffer.Writer {
	writer := buffer.MallocWriter(disconnectReqBytes)
	writer.WriteUint32s(binary.BigEndian, uint32(disconnectReqBytes-def.SizeBytes))
	writer.WriteUint8s(def.DataBit)
	writer.WriteUint8s(route.Disconnect)
	writer.WriteUint64s(binary.BigEndian, seq)
	writer.WriteUint8s(uint8(kind))
	writer.WriteInt64s(binary.BigEndian, target)
	writer.WriteBools(force)

	return writer
}

// DecodeDisconnectReq decodes a disconnect request.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {session kind + target + force}
func DecodeDisconnectReq(buf buffer.Buffer) (kind cluster.Session, target int64, force bool, err error) {
	if buf.Len() != def.B8+def.B64+def.B8 {
		err = errors.ErrInvalidMessage
		return
	}

	data := buf.Bytes()
	kind = cluster.Session(data[0])
	target = int64(binary.BigEndian.Uint64(data[def.B8 : def.B8+def.B64]))
	force = data[def.B8+def.B64] == 1

	return
}

// EncodeDisconnectRes encodes a disconnect response.
// Note that buf contains the full protocol.
// Protocol: {size + header + route + seq} + private section: {code}
func EncodeDisconnectRes(seq uint64, code uint16) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeDisconnectResFrame(seq, code))
}

// EncodeDisconnectResFrame encodes a complete single-segment frame for direct writes.
func EncodeDisconnectResFrame(seq uint64, code uint16) *buffer.Writer {
	return encodeResponseFrame(route.Disconnect, seq, code)
}

// DecodeDisconnectRes decodes a disconnect response.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {code}
func DecodeDisconnectRes(buf buffer.Buffer) (uint16, error) {
	if buf.Len() != def.CodeBytes {
		return 0, errors.ErrInvalidMessage
	}

	return binary.BigEndian.Uint16(buf.Bytes()), nil
}
