package gate

import (
	"strconv"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
)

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
