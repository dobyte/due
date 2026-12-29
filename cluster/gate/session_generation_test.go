package gate

import (
	"sync"
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/packet"
)

type pausedPushConn struct {
	*stubConn
	ready  chan struct{}
	resume chan struct{}
}

func (c *pausedPushConn) Push(buf buffer.Buffer) error {
	c.ready <- struct{}{}
	<-c.resume
	return c.stubConn.Push(buf)
}

// Hold every worker until the final recipient has disconnected and its object has been reused.
func TestMulticastRecycledTarget(t *testing.T) {
	const n = defaultBatchPushConcurrency
	var (
		sent    int64
		err     error
		s       = newSession()
		ids     = make([]int64, n+1)
		ready   = make(chan struct{}, n)
		resume  = make(chan struct{})
		unblock = sync.OnceFunc(func() { close(resume) })
		buf     = &countedBatchBuffer{}
		target  = newStubConn(n + 1)
		done    = make(chan struct{})
		timeout = time.After(5 * time.Second)
	)
	defer unblock()
	for i := range n {
		ids[i] = int64(i + 1)
		s.addConn(&pausedPushConn{newStubConn(ids[i]), ready, resume})
	}
	ids[n] = target.id
	s.addConn(target)
	go func() {
		sent, err = s.multicast(cluster.Conn, ids, true, buf)
		close(done)
	}()
	for range n {
		select {
		case <-ready:
		case <-timeout:
			t.Fatal("workers did not reach the barrier")
		}
	}
	if !s.remConn(target) {
		t.Fatal("target was not registered")
	}
	target.id++
	s.addConn(target)
	unblock()
	select {
	case <-done:
	case <-timeout:
		t.Fatal("multicast did not finish")
	}
	if err != nil || sent != n || target.pushes != 0 || target.closes != 0 {
		t.Fatalf("sent=%d pushes=%d closes=%d err=%v", sent, target.pushes, target.closes, err)
	}
	if got := buf.releases.Load(); got != n+1 {
		t.Fatalf("releases=%d, want %d", got, n+1)
	}
}

type replacingConn struct {
	*stubConn
	pushedID int64
	closedID int64
}

func (c *replacingConn) PushIf(id int64, buf buffer.Buffer) error {
	c.pushedID = id
	if c.id != id {
		return errors.ErrConnectionClosed
	}
	c.id++
	buf.Release()
	return nil
}

func (c *replacingConn) GraceCloseIf(id int64) error {
	c.closedID = id
	if c.id != id {
		return errors.ErrConnectionClosed
	}
	return c.Close()
}

func TestDeliveryPreservesIDThroughDisconnect(t *testing.T) {
	var (
		snapshot []connRef
		s        = newSession()
		conn     = &replacingConn{stubConn: newStubConn(1)}
		buf      = &countedBatchBuffer{}
	)
	s.addConn(conn)
	if err := s.subscribe(cluster.Conn, []int64{1}, "room"); err != nil {
		t.Fatal(err)
	}
	snapshot = s.loadChannel("room").subscribers()
	if err := s.push(cluster.Conn, 1, true, buf); err != nil {
		t.Fatal(err)
	}
	if conn.pushedID != 1 || conn.closedID != 1 || conn.closes != 0 {
		t.Fatalf("push id=%d close id=%d closes=%d", conn.pushedID, conn.closedID, conn.closes)
	}
	if n, err := s.doBatchPush(false, buf, snapshot); n != 0 || !errors.Is(err, errors.ErrConnectionClosed) {
		t.Fatalf("stale snapshot sent=%d err=%v", n, err)
	}
	if buf.releases.Load() != 2 {
		t.Fatal("expected one release per delivery")
	}
}

func TestSecuredPushRecycledConnection(t *testing.T) {
	_, conn, wrapped, _ := newSecurityTestPeer(t, 1)
	buf, err := packet.PackMessage(1, 1, []byte("hello"))
	if err != nil {
		t.Fatal(err)
	}
	conn.id++
	err = wrapped.Push(buf)
	if err != nil {
		buf.Release()
	}
	for _, queued := range conn.queued {
		queued.Release()
	}
	if !errors.Is(err, errors.ErrConnectionClosed) || len(conn.queued) != 0 {
		t.Fatalf("stale encrypted delivery queued=%d err=%v", len(conn.queued), err)
	}
}

func TestMixedSubscriptionConsistency(t *testing.T) {
	const channel = "room"
	s, conn := newSessionWithUser(1, 9)
	for range 100 {
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := s.subscribe(cluster.Conn, []int64{1}, channel); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if err := s.unsubscribe(cluster.User, []int64{9}, channel); err != nil {
				t.Error(err)
			}
		})
		wg.Wait()
		_, subscribed := conn.Attr().Get(channel)
		members := s.loadChannel(channel)
		if subscribed != (members != nil && len(members.subscribers()) == 1) {
			t.Fatal("attribute and channel membership disagree")
		}
	}
	if err := s.unsubscribe(cluster.User, []int64{9}, channel); err != nil || s.loadChannel(channel) != nil {
		t.Fatal("unsubscribe left a channel behind", err)
	}
	if err := s.subscribe(cluster.User, []int64{9}, channel); err != nil {
		t.Fatal(err)
	}
	if !s.remConn(conn) || s.loadChannel(channel) != nil {
		t.Fatal("disconnect left a channel behind")
	}
}

func TestRecipientListReuse(t *testing.T) {
	const limit = 1 << maxRecipientGrade
	ref := newConnRef(1, newMockConn(1))
	for _, tc := range []struct{ size, capacity int }{{0, 1}, {1, 1}, {3, 4}, {limit, limit}, {limit + 1, limit + 1}} {
		for range 3 {
			list := acquireRecipients(tc.size)
			if len(list.refs) != 0 || cap(list.refs) != tc.capacity {
				t.Fatalf("estimate %d: len=%d cap=%d", tc.size, len(list.refs), cap(list.refs))
			}
			for _, r := range list.refs[:cap(list.refs)] {
				if r.conn != nil || r.id != 0 {
					t.Fatal("pooled list retained a connection")
				}
			}
			// A broadcast can discover more connections than its initial count.
			for range max(2, tc.size) {
				list.refs = append(list.refs, ref)
			}
			list.release()
		}
	}
}

func TestLargeMulticastRecipients(t *testing.T) {
	const (
		limit = 1 << maxRecipientGrade
		size  = 2 * limit
	)
	var (
		s   = newSession()
		ids = make([]int64, size)
	)
	for i := range size {
		conn := newMockConn(int64(i + 1))
		s.addConn(conn)
		if err := s.bind(conn.ID(), conn.ID()+size); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range []cluster.Session{cluster.Conn, cluster.User} {
		for _, n := range []int{0, 1, 64, limit, limit + 1, size} {
			// Put misses first, then repeat IDs across the pool boundary.
			clear(ids)
			for i := range n {
				ids[size-n+i] = int64(i%97 + 1)
				if kind == cluster.User {
					ids[size-n+i] += size
				}
			}
			list := s.largeMulticast(kind, ids)
			if len(list.refs) != n || (n <= limit && cap(list.refs) > limit) {
				t.Fatalf("kind=%v hits=%d len=%d cap=%d", kind, n, len(list.refs), cap(list.refs))
			}
			for i, ref := range list.refs {
				if ref.id != int64(i%97+1) || ref.conn.ID() != ref.id {
					t.Fatalf("kind=%v hits=%d wrong generation at %d", kind, n, i)
				}
			}
			list.release()
		}
	}
	// A low count must not truncate the result, including a final hit after a gap.
	s.connCount.Store(1)
	for i := range ids {
		ids[i] = 1
	}
	ids[limit] = 0
	var buf countedBatchBuffer
	if sent, err := s.multicast(cluster.Conn, ids, false, &buf); err != nil || sent != size-1 ||
		buf.delayed != size-1 || buf.releases.Load() != size-1 {
		t.Fatal(sent, err, buf.delayed, buf.releases.Load())
	}
}

func TestConcurrentFanOutSnapshots(t *testing.T) {
	const n = defaultBatchPushConcurrency + 1
	var (
		wg  sync.WaitGroup
		ids = make([]int64, n)
		s   = newSession()
	)
	for i := range ids {
		ids[i] = int64(i + 1)
		s.addConn(newMockConn(ids[i]))
	}
	if err := s.subscribe(cluster.Conn, ids, "room"); err != nil {
		t.Fatal(err)
	}
	snapshot := s.loadChannel("room").subscribers()
	for _, send := range []func(buffer.Buffer) (int64, error){
		func(buf buffer.Buffer) (int64, error) { return s.multicast(cluster.Conn, ids, false, buf) },
		func(buf buffer.Buffer) (int64, error) { return s.broadcast(cluster.Conn, false, buf) },
		func(buf buffer.Buffer) (int64, error) { return s.publish("room", false, buf) },
	} {
		wg.Go(func() {
			for range 8 {
				buf := &countedBatchBuffer{}
				sent, err := send(buf)
				if err != nil || sent != n || buf.delayed != n || buf.releases.Load() != n {
					t.Errorf("sent=%d delayed=%d releases=%d err=%v", sent, buf.delayed, buf.releases.Load(), err)
					return
				}
			}
		})
	}
	wg.Wait()
	if len(snapshot) != n {
		t.Fatalf("snapshot length=%d", len(snapshot))
	}
	for _, ref := range snapshot {
		if ref.conn == nil || ref.id != ref.conn.ID() {
			t.Fatal("channel snapshot changed")
		}
	}
}
