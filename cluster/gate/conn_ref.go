package gate

import (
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
