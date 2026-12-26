package node

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/errors"
)

type startProcessorStub struct {
	stubProcessor
	start func()
}

func (p *startProcessorStub) Start() { p.start() }

func TestActorDestroyDuringStart(t *testing.T) {
	var (
		n       = newTestNode(t)
		proc    = &startProcessorStub{}
		entered = make(chan struct{})
		resume  = make(chan struct{})
		done    = make(chan error, 1)
	)
	setWorking(n)
	t.Cleanup(n.cancel)
	proc.start = func() {
		close(entered)
		<-resume
	}
	go func() {
		_, err := n.Proxy().Spawn(func(*Actor, ...any) Processor { return proc }, WithActorKind("room"), WithActorID("1"))
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatal("Start did not run", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Start timed out")
	}
	if !n.Proxy().Kill("room", "1") || proc.destroyCount.Load() != 0 || n.counter.Load() != 1 {
		t.Error("kill must defer finalization while Start runs")
	}
	close(resume)
	select {
	case err := <-done:
		if err != nil || proc.destroyCount.Load() != 1 || n.counter.Load() != 0 {
			t.Fatal("destroy callback or wait count not finalized", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not finish")
	}
}

func TestActorSelfDestroyAndReplacement(t *testing.T) {
	var (
		n    = newTestNode(t)
		proc = &startProcessorStub{}
	)
	setWorking(n)
	t.Cleanup(n.cancel)
	old, err := n.Proxy().Spawn(func(a *Actor, _ ...any) Processor {
		proc.start = func() {
			if !a.Destroy() || proc.destroyCount.Load() != 0 {
				t.Error("self destruction during Start")
			}
		}
		return proc
	}, WithActorKind("room"), WithActorID("1"))
	if err != nil || proc.destroyCount.Load() != 1 {
		t.Fatal("self destruction failed", err)
	}
	current, err := n.Proxy().Spawn(newStubProcessorCreator(), WithActorKind("room"), WithActorID("1"))
	if err != nil {
		t.Fatal(err)
	}
	defer current.Destroy()
	if err := n.scheduler.bindActor(1, "room", "1"); err != nil {
		t.Fatal(err)
	}
	if old.Destroy() {
		t.Fatal("stale Destroy reported success")
	}
	if got, ok := n.scheduler.loadActor(1, "room"); !ok || got != current || !current.started() {
		t.Fatal("stale handle removed replacement")
	}
}

func TestTaskFromDeferPreservesNewStage(t *testing.T) {
	for _, kind := range []Kind{Event, Request} {
		var (
			version int32
			ctx     Context
			called  atomic.Bool
			ready   = make(chan struct{})
			resume  = make(chan struct{})
			n       = newTestNode(t)
		)
		setWorking(n)
		t.Cleanup(n.cancel)
		if kind == Event {
			ctx = n.evtPool.Get().(*event)
		} else {
			ctx = n.reqPool.Get().(*request)
		}
		version = ctx.incrVersion()
		ctx.Defer(func() { t.Error("previous callback survived handoff") })
		ctx.Defer(func() {
			ctx.Task(func(next Context) {
				next.Defer(func() { called.Store(true) })
				close(ready)
				<-resume
			})
			select {
			case <-ready:
			case <-time.After(2 * time.Second):
				t.Error("task did not start")
			}
		})
		ctx.compareVersionExecDefer(version)
		ctx.compareVersionRecycle(version)
		close(resume)
		waitActorReady(t, func() bool { return n.counter.Load() == 0 })
		if !called.Load() {
			t.Errorf("kind %v lost the task callback", kind)
		}
	}
}

func TestEventNextCancelsPriorDefers(t *testing.T) {
	n, e := newWorkingEvent(t)
	t.Cleanup(n.cancel)
	e.event = cluster.Connect
	var after bool
	n.trigger.events[cluster.Connect] = func(ctx Context) {
		ctx.Defer(func() { t.Error("old defer fired") })
		if err := ctx.Next(); err != nil {
			t.Error(err)
		}
		ctx.Defer(func() { after = true })
	}
	n.trigger.handle(e)
	if !after {
		t.Fatal("Next discarded a subsequent callback")
	}
}

func TestFailedActorNextPreservesRemainingDefers(t *testing.T) {
	act, n := newActorQueueFixture(t, 1, time.Second)
	act.messageQueue.Close()
	for _, kind := range []Kind{Request, Event} {
		var (
			called  bool
			ctx     = actorQueueContext(n, kind)
			version = ctx.incrVersion()
		)
		ctx.Defer(func() { called = true })
		ctx.Defer(func() {
			if err := act.Next(ctx); !errors.Is(err, errors.ErrQueueClosed) {
				t.Errorf("kind %v expected closed queue, got %v", kind, err)
			}
		})
		ctx.compareVersionExecDefer(version)
		ctx.compareVersionRecycle(version)
		if !called {
			t.Errorf("kind %v failed handoff discarded pending callback", kind)
		}
	}
}
