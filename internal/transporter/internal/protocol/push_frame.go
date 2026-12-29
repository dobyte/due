package protocol

import (
	"sync"
	"sync/atomic"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
)

var pushFrames = sync.Pool{New: func() any { return new(PushFrame) }}

// PushFrame owns a private header and one release of the payload. Each
// recipient advances its own view, never the shared payload's read index.
type PushFrame struct {
	header [pushReqBytes]byte
	body   *buffer.Bytes
	offset int
	refs   atomic.Int32
}

// EncodePushFrame transfers one payload reference to the outgoing frame.
// Only the transport owns the frame, until its last Release.
func EncodePushFrame(seq uint64, kind cluster.Session, target int64, disconnect bool, message *buffer.Bytes) buffer.Buffer {
	if prependPush(seq, kind, target, disconnect, message) {
		return message
	}
	f := pushFrames.Get().(*PushFrame)
	f.body = message
	f.refs.Store(1)
	writePushHeader(f.header[:], message.Len(), seq, kind, target, disconnect)
	return f
}

func (f *PushFrame) Len() int {
	return pushReqBytes + f.body.Len() - f.offset
}

func (f *PushFrame) Nodes() int {
	if f.offset < pushReqBytes && f.body.Len() != 0 {
		return 2
	}
	if f.Len() > 0 {
		return 1
	}
	return 0
}

func (f *PushFrame) Slide(n int) bool {
	if n < 0 || n > f.Len() {
		return false
	}
	f.offset += n
	return true
}

func (f *PushFrame) VisitBytes(visit func([]byte) bool) bool {
	if f.offset < pushReqBytes && !visit(f.header[f.offset:pushReqBytes:pushReqBytes]) {
		return false
	}
	body := f.body.Bytes()[max(0, f.offset-pushReqBytes):]
	return len(body) == 0 || visit(body)
}

func (f *PushFrame) Bytes() []byte {
	if f.offset >= pushReqBytes {
		return f.body.Bytes()[f.offset-pushReqBytes:]
	}
	data := make([]byte, 0, f.Len())
	data = append(data, f.header[f.offset:]...)
	return append(data, f.body.Bytes()...)
}

func (f *PushFrame) Delay(n int) {
	f.refs.Store(int32(max(1, n)))
}

func (f *PushFrame) Release() {
	if f.refs.Add(-1) != 0 {
		return
	}
	f.body.Release()
	f.body = nil
	f.offset = 0
	pushFrames.Put(f)
}
