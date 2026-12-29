package protocol

import (
	"encoding/binary"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/codes"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
)

const statReqBytes = def.MinFrameSize + def.B8

// EncodeStatReq encodes a stat request.
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {session kind}
func EncodeStatReq(seq uint64, kind cluster.Session) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeStatReqFrame(seq, kind))
}

// EncodeStatReqFrame encodes a complete single-segment frame for direct writes.
func EncodeStatReqFrame(seq uint64, kind cluster.Session) *buffer.Writer {
	writer := buffer.MallocWriter(statReqBytes)
	writer.WriteUint32s(binary.BigEndian, uint32(statReqBytes-def.SizeBytes))
	writer.WriteUint8s(def.DataBit)
	writer.WriteUint8s(route.Stat)
	writer.WriteUint64s(binary.BigEndian, seq)
	writer.WriteUint8s(uint8(kind))

	return writer
}

// DecodeStatReq decodes a stat request.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {session kind}
func DecodeStatReq(buf buffer.Buffer) (kind cluster.Session, err error) {
	if buf.Len() != def.B8 {
		err = errors.ErrInvalidMessage
		return
	}

	kind = cluster.Session(buf.Bytes()[0])

	return
}

// EncodeStatRes encodes a stat response.
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {code + [total]}
func EncodeStatRes(seq uint64, code uint16, total ...uint64) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeStatResFrame(seq, code, total...))
}

// EncodeStatResFrame encodes a complete single-segment frame for direct writes.
func EncodeStatResFrame(seq uint64, code uint16, total ...uint64) *buffer.Writer {
	return encodeResponseFrame(route.Stat, seq, code, total...)
}

// DecodeStatRes decodes a stat response.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {code + [total]}
func DecodeStatRes(buf buffer.Buffer) (code uint16, total uint64, err error) {
	if buf.Len() != def.CodeBytes && buf.Len() != def.CodeBytes+def.B64 {
		err = errors.ErrInvalidMessage
		return
	}

	data := buf.Bytes()
	code = binary.BigEndian.Uint16(data[:def.CodeBytes])

	if code == codes.OK && buf.Len() == def.CodeBytes+def.B64 {
		total = binary.BigEndian.Uint64(data[def.CodeBytes:])
	}

	return
}
