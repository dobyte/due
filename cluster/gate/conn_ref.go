package gate

import (
	"math/bits"
	"sync"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/network"
)

// connRef pairs an admitted connection with the ID it had when it was captured.
//
// Server connection objects are recycled and reused, so a delayed close must compare the captured
// ID with [network.Conn.CloseIf] instead of reading the current connection ID.
type connRef struct {
	id   int64
	conn network.Conn
}

// newConnRef pairs conn with the ID captured for this connection generation. The ID must be read
// while conn still represents the tracked connection, or taken from the admission-time entry key.
func newConnRef(id int64, conn network.Conn) connRef {
	return connRef{id: id, conn: conn}
}

// Pooled transports perform the ID check and the operation under the same
// lock. Legacy implementations with stable connection objects still work.
type conditionalPusher interface {
	PushIf(id int64, buf buffer.Buffer) error
}

// A false result leaves the reference with the caller for normal delivery.
type immediatePusher interface {
	TryPushIf(id int64, buf buffer.Buffer) bool
}

type noAckPusher interface {
	PushNoAckIf(id int64, buf buffer.Buffer) error
}

type conditionalCloser interface {
	GraceCloseIf(id int64) error
}

func (r connRef) push(buf buffer.Buffer) error {
	if c, ok := r.conn.(conditionalPusher); ok {
		return c.PushIf(r.id, buf)
	}
	if r.conn.ID() != r.id {
		return errors.ErrConnectionClosed
	}
	return r.conn.Push(buf)
}

func (r connRef) graceClose() error {
	if c, ok := r.conn.(conditionalCloser); ok {
		return c.GraceCloseIf(r.id)
	}
	if r.conn.ID() != r.id {
		return errors.ErrConnectionClosed
	}
	return r.conn.Close()
}

// Only transient multicast and broadcast lists are pooled. Channel snapshots
// can outlive a publish and must never be returned to these pools.
const maxRecipientGrade = 12 // 4096 connection references

var recipientPools [maxRecipientGrade + 1]sync.Pool

type recipientList struct {
	refs  []connRef
	grade int
}

func acquireRecipients(size int) *recipientList {
	grade := bits.Len(uint(max(size, 1) - 1))
	if grade <= maxRecipientGrade {
		if list, ok := recipientPools[grade].Get().(*recipientList); ok {
			return list
		}
		size = 1 << grade
	}
	return &recipientList{refs: make([]connRef, 0, size), grade: grade}
}

// appendPending grows by missed offers. Bound the estimate by the number
// of remaining connections and recycle smaller arrays after each growth.
func appendPending(list *recipientList, missed []connRef, remaining int) *recipientList {
	if list == nil {
		list = acquireRecipients(min(len(missed)+remaining, max(32, len(missed))))
	} else if need := len(list.refs) + len(missed); need > cap(list.refs) {
		next := acquireRecipients(min(need+remaining, max(need, 2*cap(list.refs))))
		next.refs = append(next.refs, list.refs...)
		list.release()
		list = next
	}
	list.refs = append(list.refs, missed...)
	return list
}

// release drops oversized lists and snapshots that outgrew their estimate.
// Clear references before pooling so idle lists cannot keep connections alive.
func (l *recipientList) release() {
	if l.grade > maxRecipientGrade || cap(l.refs) != 1<<l.grade {
		return
	}
	clear(l.refs)
	l.refs = l.refs[:0]
	recipientPools[l.grade].Put(l)
}
