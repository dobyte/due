package gate

import (
	"strconv"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
)

type batchQueueConn struct {
	*mockConn
	rw sync.RWMutex
	q  *queue.Queue[buffer.Buffer]
}

func (c *batchQueueConn) TryPushIf(id int64, buf buffer.Buffer) bool {
	if !c.rw.TryRLock() {
		return false
	}
	var sent bool
	if c.id == id {
		sent, _ = c.q.TryWrite(buf)
	}
	c.rw.RUnlock()
	return sent
}

func (c *batchQueueConn) PushIf(id int64, buf buffer.Buffer) error {
	c.rw.RLock()
	err := c.q.Write(buf)
	c.rw.RUnlock()
	return err
}

func BenchmarkBatchQueue(b *testing.B) {
	for _, n := range []int{8, 128, 1024} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var (
				s      = newSession()
				refs   = make([]connRef, n)
				queues = make([]*queue.Queue[buffer.Buffer], n)
			)
			for i := range refs {
				queues[i] = queue.NewQueue[buffer.Buffer](128, 0)
				refs[i] = newConnRef(int64(i), &batchQueueConn{mockConn: newMockConn(int64(i)), q: queues[i]})
			}
			b.ReportAllocs()
			for b.Loop() {
				if sent, err := s.doBatchPush(false, buffer.MallocBytes(1024), refs); err != nil || sent != int64(n) {
					b.Fatal(sent, err)
				}
				for _, q := range queues {
					(<-q.Read()).Release()
					q.Done(false)
				}
			}
		})
	}
}

func BenchmarkSessionFanOut(b *testing.B) {
	for _, n := range []int{8, 1024} {
		var (
			s     = newSession()
			ids   = make([]int64, n)
			conns = make([]connRef, n)
		)
		for i := range n {
			ids[i] = int64(i + 1)
			conns[i] = newConnRef(ids[i], newMockConn(ids[i]))
			s.addConn(conns[i].conn)
		}
		for _, kind := range []string{"batch", "broadcast", "multicast"} {
			b.Run(kind+"/"+strconv.Itoa(n), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					var (
						count int64
						err   error
						buf   = buffer.MallocBytes(64)
					)
					switch kind {
					case "batch":
						count, err = s.doBatchPush(false, buf, conns)
					case "broadcast":
						count, err = s.broadcast(cluster.Conn, false, buf)
					case "multicast":
						count, err = s.multicast(cluster.Conn, ids, false, buf)
					}
					if count != int64(n) || err != nil {
						b.Fatal(count, err)
					}
				}
			})
		}
	}
}
