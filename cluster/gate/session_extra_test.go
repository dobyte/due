package gate

import (
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/network"
)

// stubAttr is a minimal network.Attr implementation for the session tests.
type stubAttr struct {
	m map[any]any
}

// newStubAttr creates an empty attribute store.
func newStubAttr() *stubAttr {
	return &stubAttr{m: make(map[any]any)}
}

func (a *stubAttr) Set(key, value any)      { a.m[key] = value }
func (a *stubAttr) Get(key any) (any, bool) { v, ok := a.m[key]; return v, ok }
func (a *stubAttr) Del(key any) bool        { _, ok := a.m[key]; delete(a.m, key); return ok }
func (a *stubAttr) Clear()                  { a.m = make(map[any]any) }

func (a *stubAttr) Visit(fn func(key, value any) bool) {
	for k, v := range a.m {
		if !fn(k, v) {
			return
		}
	}
}

// stubConn is a configurable network.Conn implementation for the session tests.
type stubConn struct {
	id         int64
	uid        atomic.Int64
	attr       network.Attr
	bindErr    error
	unbindErr  error
	pushErr    error
	closeErr   error
	localIP    string
	localAddr  net.Addr
	remoteIP   string
	remoteAddr net.Addr
	pushes     int
	closes     int
}

// newStubConn creates a stub connection with the given ID and a fresh attribute store.
func newStubConn(id int64) *stubConn {
	return &stubConn{id: id, attr: newStubAttr()}
}

func (c *stubConn) ID() int64          { return c.id }
func (c *stubConn) UID() int64         { return c.uid.Load() }
func (c *stubConn) Attr() network.Attr { return c.attr }

func (c *stubConn) Bind(uid int64) error {
	if c.bindErr != nil {
		return c.bindErr
	}
	c.uid.Store(uid)
	return nil
}

func (c *stubConn) Unbind() error {
	if c.unbindErr != nil {
		return c.unbindErr
	}
	c.uid.Store(0)
	return nil
}

func (c *stubConn) Push(buf buffer.Buffer) error {
	if c.pushErr != nil {
		return c.pushErr
	}
	c.pushes++
	buf.Release()
	return nil
}

func (c *stubConn) State() network.ConnState      { return network.ConnOpened }
func (c *stubConn) Close(force ...bool) error     { c.closes++; return c.closeErr }
func (c *stubConn) LocalIP() (string, error)      { return c.localIP, nil }
func (c *stubConn) LocalAddr() (net.Addr, error)  { return c.localAddr, nil }
func (c *stubConn) RemoteIP() (string, error)     { return c.remoteIP, nil }
func (c *stubConn) RemoteAddr() (net.Addr, error) { return c.remoteAddr, nil }

// CloseIf closes the connection forcibly when it is still the connection with the given ID.
func (c *stubConn) CloseIf(id int64) error {
	if c.ID() != id {
		return errors.ErrConnectionClosed
	}

	return c.Close(true)
}

// newSessionWithUser creates a session holding a single connection bound to uid.
func newSessionWithUser(cid, uid int64) (*session, *stubConn) {
	s := newSession()
	conn := newStubConn(cid)
	s.addConn(conn)
	_ = s.bind(cid, uid)
	return s, conn
}

// TestSessionKindStringExtra verifies String for every session kind, including unknown values.
func TestSessionKindStringExtra(t *testing.T) {
	cases := []struct {
		name string
		kind cluster.Session
		want string
	}{
		{"conn", cluster.Conn, "conn"},
		{"user", cluster.User, "user"},
		{"zero", cluster.Session(0), ""},
		{"unknown", cluster.Session(99), ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.kind.String(); got != c.want {
				t.Errorf("Session.String() = %q, want %q", got, c.want)
			}
		})
	}
}

// TestHasExtra verifies Has for present, missing and unknown session kinds.
func TestHasExtra(t *testing.T) {
	s, _ := newSessionWithUser(1, 100)

	cases := []struct {
		name        string
		kind        cluster.Session
		target      int64
		wantOK      bool
		wantInvalid bool
	}{
		{"conn present", cluster.Conn, 1, true, false},
		{"conn missing", cluster.Conn, 2, false, false},
		{"user present", cluster.User, 100, true, false},
		{"user missing", cluster.User, 200, false, false},
		{"invalid kind", cluster.Session(0), 1, false, true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ok, err := s.has(c.kind, c.target)
			if ok != c.wantOK {
				t.Errorf("Has() ok = %v, want %v", ok, c.wantOK)
			}
			if c.wantInvalid {
				if err != errors.ErrInvalidSessionKind {
					t.Errorf("Has() error = %v, want %v", err, errors.ErrInvalidSessionKind)
				}
			} else if err != nil {
				t.Errorf("Has() error = %v, want nil", err)
			}
		})
	}
}

// TestBindExtra verifies the binding and replacement rules of Bind.
func TestBindExtra(t *testing.T) {
	t.Run("conn not found", func(t *testing.T) {
		s := newSession()
		if err := s.bind(1, 100); err != errors.ErrNotFoundSession {
			t.Errorf("Bind() error = %v, want %v", err, errors.ErrNotFoundSession)
		}
	})

	t.Run("bind success", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		s.addConn(conn)

		if err := s.bind(1, 100); err != nil {
			t.Fatalf("Bind() error = %v, want nil", err)
		}
		if conn.UID() != 100 {
			t.Errorf("conn uid = %d, want 100", conn.UID())
		}
		if s.loadUserShard(100).conns[100] != conn {
			t.Error("the conn must be registered under the new uid")
		}
	})

	t.Run("rebind same uid is a no-op", func(t *testing.T) {
		s, conn := newSessionWithUser(1, 100)

		if err := s.bind(1, 100); err != nil {
			t.Fatalf("Bind() error = %v, want nil", err)
		}
		if s.loadUserShard(100).conns[100] != conn {
			t.Error("the binding must be unchanged")
		}
	})

	t.Run("rebind different uid drops the old binding", func(t *testing.T) {
		s, conn := newSessionWithUser(1, 100)

		if err := s.bind(1, 200); err != nil {
			t.Fatalf("Bind() error = %v, want nil", err)
		}
		if _, ok := s.loadUserShard(100).conns[100]; ok {
			t.Error("the old uid binding must be dropped")
		}
		if s.loadUserShard(200).conns[200] != conn {
			t.Error("the conn must be registered under the new uid")
		}
	})

	t.Run("replacing a binding closes the old conn", func(t *testing.T) {
		s := newSession()
		old := newStubConn(1)
		replacement := newStubConn(2)
		s.addConn(old)
		s.addConn(replacement)

		_ = s.bind(1, 100)
		if err := s.bind(2, 100); err != nil {
			t.Fatalf("Bind() error = %v, want nil", err)
		}
		if old.closes != 1 {
			t.Errorf("old conn close count = %d, want 1", old.closes)
		}
		if s.loadUserShard(100).conns[100] != replacement {
			t.Error("the replacement conn must own the uid")
		}
	})

	t.Run("close error while replacing is tolerated", func(t *testing.T) {
		s := newSession()
		old := newStubConn(1)
		old.closeErr = errors.New("close failed")
		replacement := newStubConn(2)
		s.addConn(old)
		s.addConn(replacement)

		_ = s.bind(1, 100)
		if err := s.bind(2, 100); err != nil {
			t.Errorf("Bind() error = %v, want nil", err)
		}
		if old.closes != 1 {
			t.Errorf("old conn close count = %d, want 1", old.closes)
		}
	})

	t.Run("conn bind failure is reported", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		want := errors.New("bind failed")
		conn.bindErr = want
		s.addConn(conn)

		if err := s.bind(1, 100); err != want {
			t.Errorf("Bind() error = %v, want %v", err, want)
		}
	})

	t.Run("rebind failure keeps the old binding", func(t *testing.T) {
		s, _ := newSessionWithUser(1, 100)
		conn := s.loadConnShard(1).conns[1]
		conn.(*stubConn).bindErr = errors.New("bind failed")

		if err := s.bind(1, 200); err == nil {
			t.Error("Bind() must report the underlying bind failure")
		}
		if _, ok := s.loadUserShard(100).conns[100]; !ok {
			t.Error("the old binding must be kept when the rebind fails")
		}
	})
}

// TestUnbindExtra verifies Unbind for success, missing users and failing unbind calls.
func TestUnbindExtra(t *testing.T) {
	t.Run("not found", func(t *testing.T) {
		s := newSession()
		if _, err := s.remove(100); err != errors.ErrNotFoundSession {
			t.Errorf("Unbind() error = %v, want %v", err, errors.ErrNotFoundSession)
		}
	})

	t.Run("success", func(t *testing.T) {
		s, conn := newSessionWithUser(1, 100)

		cid, err := s.remove(100)
		if err != nil {
			t.Fatalf("Unbind() error = %v, want nil", err)
		}
		if cid != 1 {
			t.Errorf("Unbind() conn id = %d, want 1", cid)
		}
		if conn.UID() != 0 {
			t.Errorf("conn uid = %d, want 0", conn.UID())
		}
		if _, ok := s.loadUserShard(100).conns[100]; ok {
			t.Error("the user binding must be removed")
		}
	})

	t.Run("unbind error is tolerated", func(t *testing.T) {
		s, conn := newSessionWithUser(1, 100)
		conn.unbindErr = errors.New("unbind failed")

		cid, err := s.remove(100)
		if err != nil {
			t.Fatalf("Unbind() error = %v, want nil", err)
		}
		if cid != 1 {
			t.Errorf("Unbind() conn id = %d, want 1", cid)
		}
	})
}

// locationCall wraps a location accessor so that it can be exercised uniformly.
type locationCall struct {
	name string
	call func(s *session, kind cluster.Session, target int64) (any, error)
}

// TestLocationAccessors verifies the local and remote address accessors.
func TestLocationAccessors(t *testing.T) {
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8080}
	s := newSession()
	conn := newStubConn(1)
	conn.localIP = "127.0.0.1"
	conn.localAddr = addr
	conn.remoteIP = "10.0.0.1"
	conn.remoteAddr = addr
	s.addConn(conn)
	if err := s.bind(1, 100); err != nil {
		t.Fatalf("Bind() error = %v, want nil", err)
	}

	calls := []locationCall{
		{"LocalIP", func(s *session, kind cluster.Session, target int64) (any, error) { return s.localIP(kind, target) }},
		{"LocalAddr", func(s *session, kind cluster.Session, target int64) (any, error) { return s.localAddr(kind, target) }},
		{"RemoteIP", func(s *session, kind cluster.Session, target int64) (any, error) { return s.remoteIP(kind, target) }},
		{"RemoteAddr", func(s *session, kind cluster.Session, target int64) (any, error) { return s.remoteAddr(kind, target) }},
	}

	for _, c := range calls {
		t.Run(c.name+"/conn", func(t *testing.T) {
			v, err := c.call(s, cluster.Conn, 1)
			if err != nil {
				t.Errorf("%s(Conn) error = %v, want nil", c.name, err)
			}
			if v == nil {
				t.Errorf("%s(Conn) value = nil, want non-nil", c.name)
			}
		})

		t.Run(c.name+"/user", func(t *testing.T) {
			v, err := c.call(s, cluster.User, 100)
			if err != nil {
				t.Errorf("%s(User) error = %v, want nil", c.name, err)
			}
			if v == nil {
				t.Errorf("%s(User) value = nil, want non-nil", c.name)
			}
		})

		t.Run(c.name+"/missing", func(t *testing.T) {
			if _, err := c.call(s, cluster.Conn, 999); err != errors.ErrNotFoundSession {
				t.Errorf("%s(Conn) error = %v, want %v", c.name, err, errors.ErrNotFoundSession)
			}
		})

		t.Run(c.name+"/invalid kind", func(t *testing.T) {
			if _, err := c.call(s, cluster.Session(0), 1); err != errors.ErrInvalidSessionKind {
				t.Errorf("%s error = %v, want %v", c.name, err, errors.ErrInvalidSessionKind)
			}
		})
	}
}

// TestCloseExtra verifies Close for found, missing and failing sessions.
func TestCloseExtra(t *testing.T) {
	s := newSession()
	conn := newStubConn(1)
	s.addConn(conn)

	if err := s.close(cluster.Conn, 1); err != nil {
		t.Errorf("Close() error = %v, want nil", err)
	}
	if conn.closes != 1 {
		t.Errorf("conn close count = %d, want 1", conn.closes)
	}

	if err := s.close(cluster.Conn, 2); err != errors.ErrNotFoundSession {
		t.Errorf("Close() error = %v, want %v", err, errors.ErrNotFoundSession)
	}

	if err := s.close(cluster.Session(0), 1); err != errors.ErrInvalidSessionKind {
		t.Errorf("Close() error = %v, want %v", err, errors.ErrInvalidSessionKind)
	}

	conn.closeErr = errors.New("close failed")
	if err := s.close(cluster.Conn, 1); err == nil {
		t.Error("Close() must report the underlying close failure")
	}
}

// TestPushExtra verifies Push for missing sessions, failures and the disconnect flag.
func TestPushExtra(t *testing.T) {
	t.Run("conn not found releases buffer", func(t *testing.T) {
		s := newSession()
		buf := buffer.NewBytes([]byte("data"))

		if err := s.push(cluster.Conn, 1, false, buf); err != errors.ErrNotFoundSession {
			t.Errorf("Push() error = %v, want %v", err, errors.ErrNotFoundSession)
		}
		if buf.Len() != 0 {
			t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
		}
	})

	t.Run("push success", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		s.addConn(conn)

		if err := s.push(cluster.Conn, 1, false, buffer.NewBytes([]byte("data"))); err != nil {
			t.Errorf("Push() error = %v, want nil", err)
		}
		if conn.pushes != 1 {
			t.Errorf("conn push count = %d, want 1", conn.pushes)
		}
	})

	t.Run("push failure releases buffer", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		want := errors.New("push failed")
		conn.pushErr = want
		s.addConn(conn)

		buf := buffer.NewBytes([]byte("data"))
		if err := s.push(cluster.Conn, 1, false, buf); err != want {
			t.Errorf("Push() error = %v, want %v", err, want)
		}
		if buf.Len() != 0 {
			t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
		}
	})

	t.Run("push with disconnect closes conn", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		s.addConn(conn)

		if err := s.push(cluster.Conn, 1, true, buffer.NewBytes([]byte("data"))); err != nil {
			t.Errorf("Push() error = %v, want nil", err)
		}
		if conn.closes != 1 {
			t.Errorf("conn close count = %d, want 1", conn.closes)
		}
	})

	t.Run("push disconnect close error is tolerated", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		conn.closeErr = errors.New("close failed")
		s.addConn(conn)

		if err := s.push(cluster.Conn, 1, true, buffer.NewBytes([]byte("data"))); err != nil {
			t.Errorf("Push() error = %v, want nil", err)
		}
	})

	t.Run("push by user", func(t *testing.T) {
		s, conn := newSessionWithUser(1, 100)

		if err := s.push(cluster.User, 100, false, buffer.NewBytes([]byte("data"))); err != nil {
			t.Errorf("Push() error = %v, want nil", err)
		}
		if conn.pushes != 1 {
			t.Errorf("conn push count = %d, want 1", conn.pushes)
		}
	})
}

// TestMulticastExtra verifies Multicast for empty targets, unknown kinds and batch pushes.
func TestMulticastExtra(t *testing.T) {
	t.Run("empty targets", func(t *testing.T) {
		s := newSession()
		buf := buffer.NewBytes([]byte("data"))

		n, err := s.multicast(cluster.Conn, nil, false, buf)
		if n != 0 || err != nil {
			t.Errorf("Multicast() = (%d, %v), want (0, nil)", n, err)
		}
		if buf.Len() != 0 {
			t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
		}
	})

	t.Run("invalid kind", func(t *testing.T) {
		s := newSession()
		buf := buffer.NewBytes([]byte("data"))

		n, err := s.multicast(cluster.Session(0), []int64{1}, false, buf)
		if n != 0 || err != errors.ErrInvalidSessionKind {
			t.Errorf("Multicast() = (%d, %v), want (0, %v)", n, err, errors.ErrInvalidSessionKind)
		}
		if buf.Len() != 0 {
			t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
		}
	})

	t.Run("no matching conns", func(t *testing.T) {
		s := newSession()
		buf := buffer.NewBytes([]byte("data"))

		n, err := s.multicast(cluster.Conn, []int64{1, 2}, false, buf)
		if n != 0 || err != nil {
			t.Errorf("Multicast() = (%d, %v), want (0, nil)", n, err)
		}
		if buf.Len() != 0 {
			t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
		}
	})

	t.Run("single conn", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		s.addConn(conn)

		n, err := s.multicast(cluster.Conn, []int64{1, 2}, false, buffer.NewBytes([]byte("data")))
		if n != 1 || err != nil {
			t.Errorf("Multicast() = (%d, %v), want (1, nil)", n, err)
		}
		if conn.pushes != 1 {
			t.Errorf("conn push count = %d, want 1", conn.pushes)
		}
	})

	t.Run("single conn push failure", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		conn.pushErr = errors.New("push failed")
		s.addConn(conn)

		buf := buffer.NewBytes([]byte("data"))
		n, err := s.multicast(cluster.Conn, []int64{1, 2}, false, buf)
		if n != 0 || err == nil {
			t.Errorf("Multicast() = (%d, %v), want (0, non-nil)", n, err)
		}
		if buf.Len() != 0 {
			t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
		}
	})

	t.Run("single conn with disconnect", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		s.addConn(conn)

		n, err := s.multicast(cluster.Conn, []int64{1}, true, buffer.NewBytes([]byte("data")))
		if n != 1 || err != nil {
			t.Errorf("Multicast() = (%d, %v), want (1, nil)", n, err)
		}
		if conn.closes != 1 {
			t.Errorf("conn close count = %d, want 1", conn.closes)
		}
	})

	t.Run("multiple conns", func(t *testing.T) {
		s := newSession()
		c1, c2, c3 := newStubConn(1), newStubConn(2), newStubConn(3)
		s.addConn(c1)
		s.addConn(c2)
		s.addConn(c3)

		n, err := s.multicast(cluster.Conn, []int64{1, 2, 3}, false, buffer.NewBytes([]byte("data")))
		if n != 3 || err != nil {
			t.Errorf("Multicast() = (%d, %v), want (3, nil)", n, err)
		}
	})

	t.Run("multiple conns with disconnect", func(t *testing.T) {
		s := newSession()
		c1, c2 := newStubConn(1), newStubConn(2)
		c2.closeErr = errors.New("close failed")
		s.addConn(c1)
		s.addConn(c2)

		n, err := s.multicast(cluster.Conn, []int64{1, 2}, true, buffer.NewBytes([]byte("data")))
		if n != 2 || err != nil {
			t.Errorf("Multicast() = (%d, %v), want (2, nil)", n, err)
		}
		if c1.closes != 1 || c2.closes != 1 {
			t.Errorf("close counts = (%d, %d), want (1, 1)", c1.closes, c2.closes)
		}
	})

	t.Run("multiple conns partial failure", func(t *testing.T) {
		s := newSession()
		c1, c2 := newStubConn(1), newStubConn(2)
		c2.pushErr = errors.New("push failed")
		s.addConn(c1)
		s.addConn(c2)

		n, err := s.multicast(cluster.Conn, []int64{1, 2}, false, buffer.NewBytes([]byte("data")))
		if n != 1 || err != nil {
			t.Errorf("Multicast() = (%d, %v), want (1, nil)", n, err)
		}
	})

	t.Run("multiple conns total failure", func(t *testing.T) {
		s := newSession()
		c1, c2 := newStubConn(1), newStubConn(2)
		c1.pushErr = errors.New("push failed")
		c2.pushErr = errors.New("push failed")
		s.addConn(c1)
		s.addConn(c2)

		n, err := s.multicast(cluster.Conn, []int64{1, 2}, false, buffer.NewBytes([]byte("data")))
		if n != 0 || err == nil {
			t.Errorf("Multicast() = (%d, %v), want (0, non-nil)", n, err)
		}
	})

	t.Run("by user", func(t *testing.T) {
		s := newSession()
		c1, c2 := newStubConn(1), newStubConn(2)
		s.addConn(c1)
		s.addConn(c2)
		_ = s.bind(1, 100)
		_ = s.bind(2, 200)

		n, err := s.multicast(cluster.User, []int64{100, 200}, false, buffer.NewBytes([]byte("data")))
		if n != 2 || err != nil {
			t.Errorf("Multicast() = (%d, %v), want (2, nil)", n, err)
		}
	})
}

// TestBroadcastExtra verifies Broadcast for unknown kinds, empty sessions and batch pushes.
func TestBroadcastExtra(t *testing.T) {
	t.Run("invalid kind", func(t *testing.T) {
		s := newSession()
		buf := buffer.NewBytes([]byte("data"))

		n, err := s.broadcast(cluster.Session(0), false, buf)
		if n != 0 || err != errors.ErrInvalidSessionKind {
			t.Errorf("Broadcast() = (%d, %v), want (0, %v)", n, err, errors.ErrInvalidSessionKind)
		}
		if buf.Len() != 0 {
			t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
		}
	})

	t.Run("no conns", func(t *testing.T) {
		s := newSession()
		buf := buffer.NewBytes([]byte("data"))

		n, err := s.broadcast(cluster.Conn, false, buf)
		if n != 0 || err != nil {
			t.Errorf("Broadcast() = (%d, %v), want (0, nil)", n, err)
		}
		if buf.Len() != 0 {
			t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
		}
	})

	t.Run("single conn", func(t *testing.T) {
		s := newSession()
		s.addConn(newStubConn(1))

		n, err := s.broadcast(cluster.Conn, false, buffer.NewBytes([]byte("data")))
		if n != 1 || err != nil {
			t.Errorf("Broadcast() = (%d, %v), want (1, nil)", n, err)
		}
	})

	t.Run("multiple conns", func(t *testing.T) {
		s := newSession()
		s.addConn(newStubConn(1))
		s.addConn(newStubConn(2))

		n, err := s.broadcast(cluster.Conn, false, buffer.NewBytes([]byte("data")))
		if n != 2 || err != nil {
			t.Errorf("Broadcast() = (%d, %v), want (2, nil)", n, err)
		}
	})

	t.Run("by user", func(t *testing.T) {
		s := newSession()
		c1, c2 := newStubConn(1), newStubConn(2)
		s.addConn(c1)
		s.addConn(c2)
		_ = s.bind(1, 100)
		_ = s.bind(2, 200)

		n, err := s.broadcast(cluster.User, false, buffer.NewBytes([]byte("data")))
		if n != 2 || err != nil {
			t.Errorf("Broadcast() = (%d, %v), want (2, nil)", n, err)
		}
	})
}

// TestPublishExtra verifies Publish for missing, single and multiple subscribers.
func TestPublishExtra(t *testing.T) {
	t.Run("no subscribers", func(t *testing.T) {
		s := newSession()
		buf := buffer.NewBytes([]byte("data"))

		n, err := s.publish("chat", false, buf)
		if n != 0 || err != nil {
			t.Errorf("Publish() = (%d, %v), want (0, nil)", n, err)
		}
		if buf.Len() != 0 {
			t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
		}
	})

	t.Run("single subscriber", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		s.addConn(conn)
		if err := s.subscribe(cluster.Conn, []int64{1}, "chat"); err != nil {
			t.Fatalf("Subscribe() error = %v, want nil", err)
		}

		n, err := s.publish("chat", false, buffer.NewBytes([]byte("data")))
		if n != 1 || err != nil {
			t.Errorf("Publish() = (%d, %v), want (1, nil)", n, err)
		}
		if conn.pushes != 1 {
			t.Errorf("conn push count = %d, want 1", conn.pushes)
		}
	})

	t.Run("multiple subscribers", func(t *testing.T) {
		s := newSession()
		s.addConn(newStubConn(1))
		s.addConn(newStubConn(2))
		s.addConn(newStubConn(3))
		if err := s.subscribe(cluster.Conn, []int64{1, 2, 3}, "chat"); err != nil {
			t.Fatalf("Subscribe() error = %v, want nil", err)
		}

		n, err := s.publish("chat", false, buffer.NewBytes([]byte("data")))
		if n != 3 || err != nil {
			t.Errorf("Publish() = (%d, %v), want (3, nil)", n, err)
		}
	})
}

// TestSubscribeExtra verifies Subscribe for empty targets, unknown kinds and channel creation.
func TestSubscribeExtra(t *testing.T) {
	t.Run("empty targets", func(t *testing.T) {
		s := newSession()
		if err := s.subscribe(cluster.Conn, nil, "chat"); err != nil {
			t.Errorf("Subscribe() error = %v, want nil", err)
		}
	})

	t.Run("invalid kind", func(t *testing.T) {
		s := newSession()
		if err := s.subscribe(cluster.Session(0), []int64{1}, "chat"); err != errors.ErrInvalidSessionKind {
			t.Errorf("Subscribe() error = %v, want %v", err, errors.ErrInvalidSessionKind)
		}
	})

	t.Run("missing target is skipped", func(t *testing.T) {
		s := newSession()
		if err := s.subscribe(cluster.Conn, []int64{99}, "chat"); err != nil {
			t.Errorf("Subscribe() error = %v, want nil", err)
		}
		if channelCount(s) != 0 {
			t.Errorf("channel count = %d, want 0", channelCount(s))
		}
	})

	t.Run("existing and new channels", func(t *testing.T) {
		s := newSession()
		c1, c2 := newStubConn(1), newStubConn(2)
		s.addConn(c1)
		s.addConn(c2)

		if err := s.subscribe(cluster.Conn, []int64{1}, "chat"); err != nil {
			t.Fatalf("Subscribe() error = %v, want nil", err)
		}
		if err := s.subscribe(cluster.Conn, []int64{2}, "chat"); err != nil {
			t.Fatalf("Subscribe() error = %v, want nil", err)
		}
		if channelSubscriberCount(s, "chat") != 2 {
			t.Errorf("subscriber count = %d, want 2", channelSubscriberCount(s, "chat"))
		}
		if _, ok := c1.Attr().Get("chat"); !ok {
			t.Error("the subscription must be recorded as a conn attribute")
		}
	})

	t.Run("by user", func(t *testing.T) {
		s, _ := newSessionWithUser(1, 100)

		if err := s.subscribe(cluster.User, []int64{100}, "chat"); err != nil {
			t.Fatalf("Subscribe() error = %v, want nil", err)
		}
		if channelSubscriberCount(s, "chat") != 1 {
			t.Errorf("subscriber count = %d, want 1", channelSubscriberCount(s, "chat"))
		}
	})
}

// TestUnsubscribeExtra verifies Unsubscribe for empty targets, unknown kinds and removal rules.
func TestUnsubscribeExtra(t *testing.T) {
	t.Run("empty targets", func(t *testing.T) {
		s := newSession()
		if err := s.unsubscribe(cluster.Conn, nil, "chat"); err != nil {
			t.Errorf("Unsubscribe() error = %v, want nil", err)
		}
	})

	t.Run("invalid kind", func(t *testing.T) {
		s := newSession()
		if err := s.unsubscribe(cluster.Session(0), []int64{1}, "chat"); err != errors.ErrInvalidSessionKind {
			t.Errorf("Unsubscribe() error = %v, want %v", err, errors.ErrInvalidSessionKind)
		}
	})

	t.Run("missing target is skipped", func(t *testing.T) {
		s := newSession()
		if err := s.unsubscribe(cluster.Conn, []int64{99}, "chat"); err != nil {
			t.Errorf("Unsubscribe() error = %v, want nil", err)
		}
	})

	t.Run("not subscribed is skipped", func(t *testing.T) {
		s := newSession()
		s.addConn(newStubConn(1))

		if err := s.unsubscribe(cluster.Conn, []int64{1}, "chat"); err != nil {
			t.Errorf("Unsubscribe() error = %v, want nil", err)
		}
		if channelCount(s) != 0 {
			t.Errorf("channel count = %d, want 0", channelCount(s))
		}
	})

	t.Run("removes the last subscriber and the channel", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		s.addConn(conn)
		_ = s.subscribe(cluster.Conn, []int64{1}, "chat")

		if err := s.unsubscribe(cluster.Conn, []int64{1}, "chat"); err != nil {
			t.Fatalf("Unsubscribe() error = %v, want nil", err)
		}
		if channelCount(s) != 0 {
			t.Errorf("channel count = %d, want 0", channelCount(s))
		}
		if _, ok := conn.Attr().Get("chat"); ok {
			t.Error("the subscription attribute must be removed")
		}
	})

	t.Run("keeps the channel with remaining subscribers", func(t *testing.T) {
		s := newSession()
		s.addConn(newStubConn(1))
		s.addConn(newStubConn(2))
		_ = s.subscribe(cluster.Conn, []int64{1, 2}, "chat")

		if err := s.unsubscribe(cluster.Conn, []int64{1}, "chat"); err != nil {
			t.Fatalf("Unsubscribe() error = %v, want nil", err)
		}
		if channelSubscriberCount(s, "chat") != 1 {
			t.Errorf("subscriber count = %d, want 1", channelSubscriberCount(s, "chat"))
		}
	})

	t.Run("by user", func(t *testing.T) {
		s, _ := newSessionWithUser(1, 100)
		_ = s.subscribe(cluster.User, []int64{100}, "chat")

		if err := s.unsubscribe(cluster.User, []int64{100}, "chat"); err != nil {
			t.Fatalf("Unsubscribe() error = %v, want nil", err)
		}
		if channelCount(s) != 0 {
			t.Errorf("channel count = %d, want 0", channelCount(s))
		}
	})
}

// TestStatExtra verifies Stat for every kind.
func TestStatExtra(t *testing.T) {
	s := newSession()

	if n, err := s.stat(cluster.Conn); n != 0 || err != nil {
		t.Errorf("Stat(Conn) = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := s.stat(cluster.Session(0)); err != errors.ErrInvalidSessionKind {
		t.Errorf("Stat() error = %v, want %v", err, errors.ErrInvalidSessionKind)
	}

	c1, c2, c3 := newStubConn(1), newStubConn(2), newStubConn(3)
	s.addConn(c1)
	s.addConn(c2)
	s.addConn(c3)
	_ = s.bind(1, 100)
	_ = s.bind(2, 200)

	if n, err := s.stat(cluster.Conn); n != 3 || err != nil {
		t.Errorf("Stat(Conn) = (%d, %v), want (3, nil)", n, err)
	}
	if n, err := s.stat(cluster.User); n != 2 || err != nil {
		t.Errorf("Stat(User) = (%d, %v), want (2, nil)", n, err)
	}
}

// TestStatTracksMutations verifies that the session counters follow reconnects, rebinding,
// unbinding and disconnection.
func TestStatTracksMutations(t *testing.T) {
	s := newSession()
	c1, c2, c3 := newStubConn(1), newStubConn(2), newStubConn(3)
	s.addConn(c1)
	s.addConn(c2)
	s.addConn(c3)
	s.addConn(c3) // A duplicate add must not increase the count.

	assertStat := func(kind cluster.Session, want int64) {
		t.Helper()
		if got, err := s.stat(kind); err != nil || got != want {
			t.Fatalf("Stat(%v) = (%d, %v), want (%d, nil)", kind, got, err, want)
		}
	}

	assertStat(cluster.Conn, 3)
	assertStat(cluster.User, 0)

	if err := s.bind(1, 100); err != nil {
		t.Fatalf("Bind(1, 100) error = %v", err)
	}
	if err := s.bind(2, 200); err != nil {
		t.Fatalf("Bind(2, 200) error = %v", err)
	}
	assertStat(cluster.User, 2)

	// Rebind uid 100 from c1 to c3: the user count must stay unchanged.
	if err := s.bind(3, 100); err != nil {
		t.Fatalf("Bind(3, 100) error = %v", err)
	}
	assertStat(cluster.Conn, 3)
	assertStat(cluster.User, 2)

	if !s.remConn(c1) {
		t.Fatal("RemConn(c1) = false, want true")
	}
	assertStat(cluster.Conn, 2)
	assertStat(cluster.User, 2)

	if err := s.unbind(3, 100); err != nil {
		t.Fatalf("Unbind(3, 100) error = %v", err)
	}
	assertStat(cluster.User, 1)

	if !s.remConn(c2) {
		t.Fatal("RemConn(c2) = false, want true")
	}
	assertStat(cluster.Conn, 1)
	assertStat(cluster.User, 0)
}

// TestDoBatchPushEmpty verifies that an empty snapshot releases its buffer.
func TestDoBatchPushEmpty(t *testing.T) {
	s := newSession()
	buf := buffer.NewBytes([]byte("data"))

	n, err := s.doBatchPush(false, buf, nil)
	if n != 0 || err != nil {
		t.Errorf("doBatchPush() = (%d, %v), want (0, nil)", n, err)
	}
	if buf.Len() != 0 {
		t.Errorf("buffer len = %d, want 0 (released)", buf.Len())
	}
}

// blockingPushConn blocks in Push until release is closed and tracks the concurrent push count.
type blockingPushConn struct {
	stubConn
	release  chan struct{}
	started  *atomic.Int64
	inFlight *atomic.Int64
	peak     *atomic.Int64
}

func (c *blockingPushConn) Push(buf buffer.Buffer) error {
	current := c.inFlight.Add(1)
	for {
		peak := c.peak.Load()
		if current <= peak || c.peak.CompareAndSwap(peak, current) {
			break
		}
	}

	c.started.Add(1)
	<-c.release
	c.inFlight.Add(-1)
	buf.Release()

	return nil
}

// TestDoBatchPushBoundedFanOut verifies that a batch never runs more pushes concurrently than the
// configured bound.
func TestDoBatchPushBoundedFanOut(t *testing.T) {
	var (
		total    = defaultBatchPushConcurrency * 3
		limit    = int64(defaultBatchPushConcurrency)
		release  = make(chan struct{})
		started  atomic.Int64
		inFlight atomic.Int64
		peak     atomic.Int64
	)

	conns := make([]connRef, 0, total)
	for range total {
		conns = append(conns, newConnRef(0, &blockingPushConn{
			release:  release,
			started:  &started,
			inFlight: &inFlight,
			peak:     &peak,
		}))
	}

	s := newSession()
	buf := buffer.NewBytes([]byte("data"))

	var (
		done  = make(chan struct{})
		n     int64
		pushE error
	)

	go func() {
		defer close(done)
		n, pushE = s.doBatchPush(false, buf, conns)
	}()

	waitForCondition(t, 2*time.Second, func() bool {
		return started.Load() >= limit
	}, "the batch did not reach the fan-out bound")

	// Give the remaining submissions a chance to exceed the bound before releasing the pushes.
	time.Sleep(20 * time.Millisecond)
	if got := peak.Load(); got > limit {
		t.Fatalf("concurrent pushes = %d, want <= %d", got, limit)
	}

	close(release)
	<-done

	if pushE != nil || n != int64(total) {
		t.Fatalf("doBatchPush() = (%d, %v), want (%d, nil)", n, pushE, total)
	}

	if got := peak.Load(); got > limit {
		t.Fatalf("concurrent pushes = %d, want <= %d", got, limit)
	}
}

// TestRemConnExtra verifies RemConn when the connection has no attributes and when an attribute
// key is not a channel name.
func TestRemConnExtra(t *testing.T) {
	t.Run("nil attr", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		conn.attr = nil
		s.addConn(conn)

		if !s.remConn(conn) {
			t.Error("RemConn() = false, want true")
		}
	})

	t.Run("non-string attr key", func(t *testing.T) {
		s := newSession()
		conn := newStubConn(1)
		s.addConn(conn)
		conn.Attr().Set(123, struct{}{})

		if !s.remConn(conn) {
			t.Error("RemConn() = false, want true")
		}
		if _, ok := conn.Attr().Get(123); ok {
			t.Error("the connection attributes must be cleared")
		}
	})
}

// TestPublishSnapshotInvalidatesOnSubscriptionChange verifies that publish observes subscription
// changes made after a previous snapshot was built.
func TestPublishSnapshotInvalidatesOnSubscriptionChange(t *testing.T) {
	s := newSession()
	first, second := newStubConn(1), newStubConn(2)
	s.addConn(first)
	s.addConn(second)

	if err := s.subscribe(cluster.Conn, []int64{1}, "chat"); err != nil {
		t.Fatalf("Subscribe() error = %v, want nil", err)
	}
	if n, err := s.publish("chat", false, buffer.NewBytes([]byte("data"))); err != nil || n != 1 {
		t.Fatalf("Publish() = (%d, %v), want (1, nil)", n, err)
	}

	if err := s.subscribe(cluster.Conn, []int64{2}, "chat"); err != nil {
		t.Fatalf("Subscribe() error = %v, want nil", err)
	}
	if n, err := s.publish("chat", false, buffer.NewBytes([]byte("data"))); err != nil || n != 2 {
		t.Fatalf("Publish() = (%d, %v), want (2, nil)", n, err)
	}

	if err := s.unsubscribe(cluster.Conn, []int64{1}, "chat"); err != nil {
		t.Fatalf("Unsubscribe() error = %v, want nil", err)
	}
	if n, err := s.publish("chat", false, buffer.NewBytes([]byte("data"))); err != nil || n != 1 {
		t.Fatalf("Publish() = (%d, %v), want (1, nil)", n, err)
	}
	if channelSubscriberCount(s, "chat") != 1 {
		t.Fatalf("subscriber count = %d, want 1", channelSubscriberCount(s, "chat"))
	}
	if first.pushes != 2 || second.pushes != 2 {
		t.Fatalf("push counts = (%d, %d), want (2, 2)", first.pushes, second.pushes)
	}
}

// countedBatchBuffer tracks ownership without examining a released pooled buffer.
type countedBatchBuffer struct {
	buffer.Buffer
	delayed  int
	releases atomic.Int64
}

func (b *countedBatchBuffer) Delay(n int) { b.delayed = n }
func (b *countedBatchBuffer) Release()    { b.releases.Add(1) }

type batchTestConn struct {
	stubConn
	panicPush  bool
	panicClose bool
	attempts   atomic.Int64
}

type immediateConn struct {
	*stubConn
	full     bool
	broken   bool
	tries    int
	deferred int
}

func (c *immediateConn) TryPushIf(id int64, buf buffer.Buffer) bool {
	c.tries++
	if c.broken {
		panic("broken offer")
	}
	if c.full || id != c.id {
		return false
	}
	buf.Release()
	return true
}

func (c *immediateConn) PushNoAckIf(id int64, buf buffer.Buffer) error {
	if id != c.id {
		return errors.ErrConnectionClosed
	}
	c.deferred++
	buf.Release()
	return nil
}

func TestImmediateBatchOwnership(t *testing.T) {
	var (
		buf      countedBatchBuffer
		s        = newSession()
		fast     = &immediateConn{stubConn: newStubConn(1)}
		slow     = &immediateConn{stubConn: newStubConn(2), full: true}
		broken   = &immediateConn{stubConn: newStubConn(3), broken: true}
		legacy   = newStubConn(4)
		refs     = []connRef{newConnRef(2, slow), newConnRef(1, fast), newConnRef(3, broken), newConnRef(4, legacy), newConnRef(1, fast), newConnRef(5, slow)}
		original = append([]connRef(nil), refs...)
	)
	sent, err := s.doBatchPush(false, &buf, refs)
	if err != nil || sent != 4 || buf.releases.Load() != 6 || buf.delayed != 6 {
		t.Fatal(sent, err, buf.releases.Load(), buf.delayed)
	}
	if fast.tries != 2 || fast.pushes != 0 || slow.pushes != 1 || legacy.pushes != 1 || broken.pushes != 0 {
		t.Fatal("unexpected fallback or duplicate delivery")
	}
	for i, ref := range refs {
		if original[i] != ref {
			t.Fatal("modified shared snapshot")
		}
	}
	s.addConn(fast)
	if err := s.pushOne(cluster.Conn, 1, false, &buf, true); err != nil || fast.deferred != 1 {
		t.Fatal(err, fast.deferred)
	}
	if err := s.push(cluster.Conn, 1, false, &buf); err != nil || fast.pushes != 1 {
		t.Fatal(err, fast.pushes)
	}
	if _, err := s.doBatchPush(true, &buf, refs[:2]); err != nil || fast.tries != 2 || fast.closes != 1 || slow.closes != 1 {
		t.Fatal("disconnect bypassed normal delivery", err)
	}
}

func (c *batchTestConn) Push(buf buffer.Buffer) error {
	c.attempts.Add(1)
	if c.panicPush {
		panic("push")
	}
	return c.stubConn.Push(buf)
}

func (c *batchTestConn) Close(force ...bool) error {
	if c.panicClose {
		panic("close")
	}
	return c.stubConn.Close(force...)
}

func TestBatchPushOwnership(t *testing.T) {
	const n = defaultBatchPushConcurrency * 4
	for _, allFail := range []bool{false, true} {
		var (
			buf   countedBatchBuffer
			conns = make([]connRef, n)
		)
		for i := range conns {
			c := &batchTestConn{}
			switch {
			case allFail || i%4 == 0:
				c.pushErr = errors.ErrConnectionClosed
			case i%4 == 1:
				c.panicPush = true
			case i == 2:
				c.panicClose = true
			}
			conns[i] = newConnRef(c.ID(), c)
		}
		sent, err := newSession().doBatchPush(true, &buf, conns)
		if allFail {
			if sent != 0 || !errors.Is(err, errors.ErrConnectionClosed) {
				t.Fatal(sent, err)
			}
		} else if sent != n/2 || err != nil {
			t.Fatal(sent, err)
		}
		if buf.delayed != n || buf.releases.Load() != n {
			t.Fatal("incorrect release count", buf.delayed, buf.releases.Load())
		}
		for _, conn := range conns {
			c := conn.conn.(*batchTestConn)
			if c.attempts.Load() != 1 || (!c.panicClose && c.closes != c.pushes) {
				t.Fatal("incorrect delivery or disconnect count")
			}
		}
	}
}

func TestBroadcastUsesSnapshotLength(t *testing.T) {
	var (
		s   = newSession()
		buf countedBatchBuffer
	)
	for i := range 80 {
		s.addConn(newMockConn(int64(i + 1)))
	}
	// Simulate a stale capacity estimate while shards are being copied.
	s.connCount.Store(3)
	count, err := s.broadcast(cluster.Conn, false, &buf)
	if err != nil || count != 80 || buf.delayed != 80 || buf.releases.Load() != 80 {
		t.Fatal(count, err, buf.delayed, buf.releases.Load())
	}
}

func TestOfferBatchSparseRetries(t *testing.T) {
	const size = 16384
	for _, misses := range []int{1, 32, 33, 65, 4097, size / 2} {
		var (
			buf  countedBatchBuffer
			refs = make([]connRef, size)
			fast = &immediateConn{stubConn: newStubConn(1)}
			slow = &immediateConn{stubConn: newStubConn(2), full: true}
		)
		for i := range refs {
			refs[i] = newConnRef(1, fast)
			if i%2 == 0 && i/2 < misses {
				refs[i] = newConnRef(int64(i+2), slow)
			}
		}
		sent, pending, err := offerBatch(refs, &buf)
		if err != nil || pending == nil || len(pending.refs) != misses || sent != int64(size-misses) || buf.releases.Load() != sent {
			t.Fatalf("misses=%d sent=%d err=%v", misses, sent, err)
		}
		if cap(pending.refs) > max(32, 2*misses) {
			t.Fatalf("reserved %d entries for %d misses", cap(pending.refs), misses)
		}
		for i, ref := range pending.refs {
			if ref.id != int64(2*i+2) || ref.conn != slow || refs[2*i] != ref {
				t.Fatalf("wrong pending generation at %d", i)
			}
			buf.Release()
		}
		pending.release()
		if refs[0].conn != slow || buf.releases.Load() != size {
			t.Fatal("snapshot or ownership changed")
		}
	}
}

func TestOfferBatchMissedRuns(t *testing.T) {
	var (
		fast    = &immediateConn{stubConn: newStubConn(1)}
		slow    = &immediateConn{stubConn: newStubConn(2), full: true}
		ready   = newConnRef(1, fast)
		blocked = newConnRef(2, slow)
	)
	for _, tc := range []struct {
		input   []connRef
		sent    int64
		pending int
	}{
		{[]connRef{blocked, blocked}, 0, 0},
		{[]connRef{ready, ready}, 2, 0},
		{[]connRef{ready, blocked, blocked}, 1, 2},
		{[]connRef{blocked, blocked, ready, blocked}, 1, 3},
	} {
		var buf countedBatchBuffer
		sent, list, err := offerBatch(tc.input, &buf)
		if err != nil || sent != tc.sent || buf.releases.Load() != sent {
			t.Fatal(sent, err)
		}
		if tc.pending == 0 {
			if list != nil {
				t.Fatal("unexpected copy of uniform batch")
			}
		} else {
			if list == nil || len(list.refs) != tc.pending {
				t.Fatal("lost deferred targets")
			}
			for _, ref := range list.refs {
				if ref != blocked {
					t.Fatal("wrong target")
				}
			}
			list.release()
		}
	}
}
