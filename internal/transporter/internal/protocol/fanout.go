package protocol

import (
	"encoding/binary"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
	"github.com/dobyte/due/v2/internal/transporter/internal/route"
)

// EncodeBroadcastFrame builds a sequence-zero frame before sharing it across gates.
func EncodeBroadcastFrame(kind cluster.Session, disconnect bool, message buffer.Buffer) buffer.Buffer {
	if prependFanout(message, route.Broadcast, uint8(kind), "", disconnect) {
		return message
	}
	return EncodeBroadcastReq(0, kind, disconnect, message)
}

// EncodePublishFrame leaves message untouched and returns nil if the channel
// length cannot be represented by the protocol.
func EncodePublishFrame(channel string, disconnect bool, message buffer.Buffer) buffer.Buffer {
	if len(channel) > 1<<8-1 {
		return nil
	}
	if prependFanout(message, route.Publish, uint8(len(channel)), channel, disconnect) {
		return message
	}
	return EncodePublishReq(0, channel, disconnect, message)
}

// Both commands carry a single byte (session kind or channel length),
// optional channel bytes and the disconnect flag after the common header.
func prependFanout(message buffer.Buffer, command, field uint8, channel string, disconnect bool) bool {
	body, ok := message.(*buffer.Bytes)
	if !ok {
		return false
	}
	header := body.Prepend(def.MinFrameSize + def.B8 + len(channel) + def.B8)
	if header == nil {
		return false
	}
	binary.BigEndian.PutUint32(header, uint32(body.Len()-def.SizeBytes))
	header[def.SizeBytes] = def.DataBit
	header[def.SizeBytes+def.HeaderBytes] = command
	binary.BigEndian.PutUint64(header[def.MinFrameSize-def.SeqBytes:], 0)
	header[def.MinFrameSize] = field
	copy(header[def.MinFrameSize+def.B8:], channel)
	header[len(header)-1] = 0
	if disconnect {
		header[len(header)-1] = 1
	}
	return true
}
