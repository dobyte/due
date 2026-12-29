package protocol

import (
	"encoding/binary"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
)

// EncodeUnsubscribeReq encodes an unsubscribe request (at most 65535 targets per call).
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {session kind + count + targets + channel}
func EncodeUnsubscribeReq(seq uint64, kind cluster.Session, targets []int64, channel string) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeUnsubscribeReqFrame(seq, kind, targets, channel))
}

// EncodeUnsubscribeReqFrame encodes a single-segment request for direct writes.
func EncodeUnsubscribeReqFrame(seq uint64, kind cluster.Session, targets []int64, channel string) *buffer.Writer {
	return encodeSubscriptionFrame(route.Unsubscribe, seq, kind, targets, channel)
}

// DecodeUnsubscribeReq decodes an unsubscribe request.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {session kind + count + targets + channel}
func DecodeUnsubscribeReq(buf buffer.Buffer) (kind cluster.Session, targets []int64, channel string, err error) {
	var d TargetDecoder
	return d.DecodeSubscriptionReq(buf)
}

// EncodeUnsubscribeRes encodes an unsubscribe response.
// Note that buf contains the full protocol.
// Protocol: public section: {size + header + route + seq} + private section: {code}
func EncodeUnsubscribeRes(seq uint64, code uint16) *buffer.NocopyBuffer {
	return buffer.NewNocopyBuffer(EncodeUnsubscribeResFrame(seq, code))
}

// EncodeUnsubscribeResFrame encodes a complete single-segment response for direct writes.
func EncodeUnsubscribeResFrame(seq uint64, code uint16) *buffer.Writer {
	return encodeResponseFrame(route.Unsubscribe, seq, code)
}

// DecodeUnsubscribeRes decodes an unsubscribe response.
// Note that buf contains only the private section.
// Protocol: public section: {size + header + route + seq} + private section: {code}
func DecodeUnsubscribeRes(buf buffer.Buffer) (uint16, error) {
	if buf.Len() != def.CodeBytes {
		return 0, errors.ErrInvalidMessage
	}

	return binary.BigEndian.Uint16(buf.Bytes()), nil
}
