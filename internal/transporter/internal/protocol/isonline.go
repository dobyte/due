package protocol

import (
	"encoding/binary"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
)

const (
	isOnlineReqBytes = def.SizeBytes + def.HeaderBytes + def.RouteBytes + def.SeqBytes + def.B8 + def.B64
	isOnlineResBytes = def.SizeBytes + def.HeaderBytes + def.RouteBytes + def.SeqBytes + def.CodeBytes + def.B8
)

// EncodeIsOnlineReq encodes an is-online request.
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {session kind + target}
func EncodeIsOnlineReq(seq uint64, kind cluster.Session, target int64) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeIsOnlineReqFrame(seq, kind, target))
}

// EncodeIsOnlineReqFrame encodes a complete single-segment frame for direct writes.
func EncodeIsOnlineReqFrame(seq uint64, kind cluster.Session, target int64) *buffer.Writer {
	writer := buffer.MallocWriter(isOnlineReqBytes)
	writer.WriteUint32s(binary.BigEndian, uint32(isOnlineReqBytes-def.SizeBytes))
	writer.WriteUint8s(def.DataBit)
	writer.WriteUint8s(route.IsOnline)
	writer.WriteUint64s(binary.BigEndian, seq)
	writer.WriteUint8s(uint8(kind))
	writer.WriteInt64s(binary.BigEndian, target)

	return writer
}

// DecodeIsOnlineReq decodes an is-online request.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {session kind + target}
func DecodeIsOnlineReq(buf buffer.Buffer) (kind cluster.Session, target int64, err error) {
	if buf.Len() != def.B8+def.B64 {
		err = errors.ErrInvalidMessage
		return
	}

	data := buf.Bytes()
	kind = cluster.Session(data[0])
	target = int64(binary.BigEndian.Uint64(data[def.B8:]))

	return
}

// EncodeIsOnlineRes encodes an is-online response.
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {code + online state}
func EncodeIsOnlineRes(seq uint64, code uint16, isOnline bool) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeIsOnlineResFrame(seq, code, isOnline))
}

// EncodeIsOnlineResFrame encodes a complete single-segment frame for direct writes.
func EncodeIsOnlineResFrame(seq uint64, code uint16, isOnline bool) *buffer.Writer {
	writer := buffer.MallocWriter(isOnlineResBytes)
	writer.WriteUint32s(binary.BigEndian, uint32(isOnlineResBytes-def.SizeBytes))
	writer.WriteUint8s(def.DataBit)
	writer.WriteUint8s(route.IsOnline)
	writer.WriteUint64s(binary.BigEndian, seq)
	writer.WriteUint16s(binary.BigEndian, code)
	writer.WriteBools(isOnline)

	return writer
}

// DecodeIsOnlineRes decodes an is-online response.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {code + online state}
func DecodeIsOnlineRes(buf buffer.Buffer) (code uint16, isOnline bool, err error) {
	if buf.Len() != def.CodeBytes+def.B8 {
		err = errors.ErrInvalidMessage
		return
	}

	data := buf.Bytes()
	code = binary.BigEndian.Uint16(data[:def.CodeBytes])
	isOnline = data[def.CodeBytes] == 1

	return
}
