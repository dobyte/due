package protocol

import (
	"encoding/binary"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/internal/transporter/internal/codes"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
)

// Counted responses omit the total on failure and when no recipient was reached.
func encodeResponseFrame(command uint8, seq uint64, code uint16, total ...uint64) *buffer.Writer {
	var (
		writer   *buffer.Writer
		size     = def.MinFrameSize + def.CodeBytes
		hasTotal = code == codes.OK && len(total) != 0 && total[0] != 0
	)
	if hasTotal {
		size += def.B64
	}
	writer = buffer.MallocWriter(size)
	writer.WriteUint32s(binary.BigEndian, uint32(size-def.SizeBytes))
	writer.WriteUint8s(def.DataBit)
	writer.WriteUint8s(command)
	writer.WriteUint64s(binary.BigEndian, seq)
	writer.WriteUint16s(binary.BigEndian, code)
	if hasTotal {
		writer.WriteUint64s(binary.BigEndian, total[0])
	}
	return writer
}
