package node

import (
	"strconv"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/queue"
)

func BenchmarkEventDispatch(b *testing.B) {
	for _, n := range []int{8, 256, 1024} {
		b.Run("fanout/"+strconv.Itoa(n), func(b *testing.B) {
			var (
				nd   = NewNode()
				acts = make([]*Actor, n)
				evt  = &event{node: nd, event: cluster.Connect}
			)
			b.Cleanup(nd.cancel)
			for i := range n {
				act := &Actor{rw: &sync.RWMutex{}, messageQueue: queue.NewQueue[Context](1, 0)}
				act.state.Store(started)
				acts[i] = act
				nd.scheduler.subscribeEvent(cluster.Connect, act)
			}

			b.ReportAllocs()
			for b.Loop() {
				if err := nd.scheduler.dispatchEvent(evt); err != nil {
					b.Fatal(err)
				}
				for _, a := range acts {
					ctx := <-a.messageQueue.Read()
					a.messageQueue.Done(false)
					ctx.release()
				}
			}
		})
	}
	b.Run("defer", func(b *testing.B) {
		var (
			nd = NewNode()
			fn = func() {}
		)
		b.Cleanup(nd.cancel)
		b.ReportAllocs()
		for b.Loop() {
			var (
				e = nd.evtPool.Get().(*event)
				v = e.incrVersion()
			)
			e.Defer(fn)
			e.compareVersionExecDefer(v)
			e.compareVersionRecycle(v)
		}
	})
}
