package node

import (
	"sync/atomic"
	"testing"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
)

// Complete the pre-hook task before the main handler reads the request. Let
// the post-hook task read its copy only after the original has been released.
func TestHandleAsyncRouteHooks(t *testing.T) {
	var (
		preCalls  atomic.Int32
		postCalls atomic.Int32
		deferred  atomic.Int32
		n         = newTestNode(t)
		release   = make(chan struct{})
		actor     = newUnstartActor()
		msg       = buffer.NewBytes([]byte(`{"ID":42}`))
		check     = func(c Context) {
			if c.Route() != 57 || c.Seq() != 7 || c.UID() != 12 {
				t.Error("lost request metadata", c.Route(), c.Seq(), c.UID())
			}
			if !errors.Is(c.Next(), errors.ErrIllegalOperation) ||
				!errors.Is(actor.Next(c), errors.ErrIllegalOperation) {
				t.Error("route hook allowed an ownership transfer")
			}
			c.Defer(func() { deferred.Add(1) })
		}
		post = Handle(func(task Context, _ NoRequest, _ NoResponse) {
			<-release
			check(task)
			var input handlerInput
			if err := task.Parse(&input); err != nil || input.ID != 42 || task.GetValue("key") != "main" {
				t.Error("wrong post-hook snapshot", err, input)
			}
		}, Async)
	)
	n.router.SetPreRouteHandler(Handle(func(c Context, req *handlerInput, _ NoResponse) {
		preCalls.Add(1)
		check(c)
		if req.ID != 42 {
			t.Error("wrong pre-hook payload", req.ID)
		}
		c.SetValue("key", "private")
	}, Async))
	n.router.AddRouteHandler(57, func(c Context) {
		waitActorReady(t, func() bool { return n.counter.Load() == 0 })
		if c.Route() != 57 || c.GetValue("key") != nil || c.(*request).routeHook {
			t.Error("pre-hook task modified the main request")
		}
		c.SetValue("key", "main")
	})
	n.router.SetPostRouteHandler(func(c Context) {
		if postCalls.Add(1) != 1 {
			t.Error("post-hook entered twice")
			return
		}
		post(c)
	})
	setWorking(n)
	if err := n.router.deliver("", "", "", 0, 12, 7, 57, msg); err != nil {
		t.Fatal(err)
	}
	n.router.handle(waitActorReplyRegression(t, n.router.receive()))
	close(release)
	waitActorReady(t, func() bool { return n.counter.Load() == 0 })
	if preCalls.Load() != 1 || postCalls.Load() != 1 || deferred.Load() != 2 {
		t.Fatal("unexpected hook counts", preCalls.Load(), postCalls.Load(), deferred.Load())
	}
}

func TestRouteHookTransfer(t *testing.T) {
	var (
		calls int
		n     = newTestNode(t)
		actor = newUnstartActor()
		r     = n.reqPool.Get().(*request)
		hook  = func(c Context) {
			calls++
			if !errors.Is(c.Next(), errors.ErrIllegalOperation) ||
				!errors.Is(actor.Next(c), errors.ErrIllegalOperation) {
				t.Error("hook could transfer the original request")
			}
		}
	)
	n.router.SetPreRouteHandler(hook)
	n.router.SetPostRouteHandler(hook)
	n.router.AddRouteHandler(1, func(c Context) {
		calls++
		if !errors.Is(c.Next(), errors.ErrMissingDispatchStrategy) {
			t.Error("main route did not reach the scheduler")
		}
	})
	setWorking(n)
	r.route = 1
	n.router.handle(r)
	if calls != 3 || r.routeHook {
		t.Fatal("hook state escaped its scope")
	}
}

func TestTaskDeferOwnership(t *testing.T) {
	for _, kind := range []Kind{Request, Event} {
		for _, accepted := range []bool{true, false} {
			var (
				outer atomic.Int32
				inner atomic.Int32
				n     = newTestNode(t)
				c     = actorQueueContext(n, kind)
				stage = c.incrVersion()
			)
			if accepted {
				setWorking(n)
			}
			c.Defer(func() { outer.Add(1) })
			c.Task(func(task Context) {
				task.Defer(func() { inner.Add(1) })
			})
			c.compareVersionExecDefer(stage)
			c.compareVersionRecycle(stage)
			waitActorReady(t, func() bool { return n.counter.Load() == 0 })
			if accepted && (outer.Load() != 0 || inner.Load() != 1) ||
				!accepted && (outer.Load() != 1 || inner.Load() != 0) {
				t.Fatalf("kind %d, accepted %t: outer %d, inner %d", kind, accepted, outer.Load(), inner.Load())
			}
		}
	}
}
