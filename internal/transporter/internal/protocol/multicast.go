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

const multicastReqBytes = def.SizeBytes + def.HeaderBytes + def.RouteBytes + def.SeqBytes + def.B8 + def.B16 + def.B8

// EncodeMulticastReq encodes a multicast request (at most 65535 targets).
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {session kind + count + targets + disconnect + <message packet>}
func EncodeMulticastReq(seq uint64, kind cluster.Session, targets []int64, disconnect bool, message buffer.Buffer) *buffer.NocopyBuffer {
	size := multicastReqBytes + len(targets)*def.B64

	writer := buffer.MallocWriter(size)
	writer.WriteUint32s(binary.BigEndian, uint32(size-def.SizeBytes+message.Len()))
	writer.WriteUint8s(def.DataBit)
	writer.WriteUint8s(route.Multicast)
	writer.WriteUint64s(binary.BigEndian, seq)
	writer.WriteUint8s(uint8(kind))
	writer.WriteUint16s(binary.BigEndian, uint16(len(targets)))
	writer.WriteInt64s(binary.BigEndian, targets...)
	writer.WriteBools(disconnect)

	return buffer.NewNocopyBuffer(writer, message)
}

// DecodeMulticastReq decodes a multicast request.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {session kind + count + targets + disconnect + <message packet>}
func DecodeMulticastReq(req *buffer.Bytes) (cluster.Session, []int64, bool, *buffer.Bytes, error) {
	var d TargetDecoder
	return d.DecodeMulticastReq(req)
}

// DecodeMulticastReq checks the entire target list and disconnect flag before borrowing IDs.
func (d *TargetDecoder) DecodeMulticastReq(req *buffer.Bytes) (cluster.Session, []int64, bool, *buffer.Bytes, error) {
	kind, targets, offset, err := d.decodeTargets(req.Bytes(), def.B8)
	if err != nil {
		return 0, nil, false, nil, err
	}
	disconnect := req.Bytes()[offset] == 1
	req.Slide(offset + def.B8)
	return kind, targets, disconnect, req, nil
}

// EncodeMulticastRes encodes a multicast response.
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {code + [total]}
func EncodeMulticastRes(seq uint64, code uint16, total ...uint64) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeMulticastResFrame(seq, code, total...))
}

// EncodeMulticastResFrame encodes a complete single-segment response for direct writes.
func EncodeMulticastResFrame(seq uint64, code uint16, total ...uint64) *buffer.Writer {
	return encodeResponseFrame(route.Multicast, seq, code, total...)
}

// DecodeMulticastRes decodes a multicast response.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {code + [total]}
func DecodeMulticastRes(buf buffer.Buffer) (code uint16, total uint64, err error) {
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
