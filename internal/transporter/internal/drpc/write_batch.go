package drpc

import (
	"net"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/internal/transporter/internal/protocol"
)

// collectBatch borrows each segment until the write completes. Keep concrete
// visitors separate from the interface fallback so their callbacks stay local.
func collectBatch(dst *net.Buffers, batch []buffer.Buffer) {
	for _, buf := range batch {
		switch b := buf.(type) {
		case *buffer.Bytes:
			*dst = append(*dst, b.Bytes())
		case *buffer.Writer:
			*dst = append(*dst, b.Bytes())
		case *protocol.PushFrame:
			b.VisitBytes(func(part []byte) bool {
				*dst = append(*dst, part)
				return true
			})
		case *buffer.NocopyBuffer:
			b.VisitBytes(func(part []byte) bool {
				*dst = append(*dst, part)
				return true
			})
		default:
			buf.VisitBytes(func(part []byte) bool {
				*dst = append(*dst, part)
				return true
			})
		}
	}
}

// writeBatch skips vectored I/O for a single segment. WriteTo advances the
// slice, so keep the original header to reuse it and clear unwritten segments.
func writeBatch(dst *net.Buffers, conn net.Conn) error {
	var (
		err error
		all = *dst
	)
	if len(all) == 1 {
		_, err = conn.Write(all[0])
	} else {
		_, err = dst.WriteTo(conn)
	}

	clear(all)
	// append can round a batch within the limit up to a larger size class.
	// Retain a right-sized slice for the next batch instead of growing from nil.
	const limit = 4 * maxBatchWriteNum
	switch {
	case cap(all) <= limit:
		*dst = all[:0]
	case len(all) <= limit:
		*dst = make(net.Buffers, 0, limit)
	default:
		*dst = nil
	}
	return err
}
