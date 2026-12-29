package node

import (
	"slices"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/encoding/proto"
	"github.com/dobyte/due/v2/errors"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type handlerInput struct {
	ID    int
	Items []int
}

type handlerOutput struct {
	Code int
	Meta map[string]string
}

// Capture the response by value before the adapter releases its messages.
type handlerContext struct {
	*request
	replies []int
	sendErr error
	task    func(Context)
}

func (c *handlerContext) Response(v any) error {
	c.replies = append(c.replies, v.(*handlerOutput).Code)
	return c.sendErr
}

func (c *handlerContext) Task(fn func(Context)) {
	c.task = fn
}

func TestHandleMessageShapes(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts []HandlerOption
	}{
		{"pooled", nil},
		{"fresh", []HandlerOption{NoPool}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				calls int
				ctx   = &handlerContext{request: &request{node: newTestNode(t), message: []byte(`{"ID":7}`)}}
				both  = Handle(func(c Context, req *handlerInput, res *handlerOutput) {
					calls++
					if c != ctx || req.Items != nil || res.Code != 0 || res.Meta != nil {
						t.Fatal("invalid context or stale response")
					}
					res.Code = req.ID
					res.Meta = map[string]string{"field": "value"}
					req.Items = []int{4}
				}, tt.opts...)
			)
			both(ctx)
			ctx.message = []byte{}
			both(ctx)
			ctx.message = []byte(`{"ID":3}`)
			Handle(func(c Context, req *handlerInput, res NoResponse) {
				calls++
				if req.ID != 3 || res != nil {
					t.Fatal(req, res)
				}
				if err := c.Response(&handlerOutput{Code: 9}); err != nil {
					t.Fatal(err)
				}
			}, tt.opts...)(ctx)
			ctx.message = []byte("invalid")
			Handle(func(_ Context, req NoRequest, res *handlerOutput) {
				calls++
				if req != nil {
					t.Fatal("unexpected request")
				}
				res.Code = 11
			}, tt.opts...)(ctx)
			Handle(func(_ Context, req NoRequest, res NoResponse) {
				calls++
				if req != nil || res != nil {
					t.Fatal("non-nil marker")
				}
			}, tt.opts...)(ctx)
			if calls != 5 || !slices.Equal(ctx.replies, []int{7, 0, 9, 11}) {
				t.Fatal(calls, ctx.replies)
			}
		})
	}
}

func TestHandleErrors(t *testing.T) {
	var (
		calls   int
		stages  []HandlerErrorStage
		ctx     = &handlerContext{request: &request{node: newTestNode(t), message: []byte("{")}, sendErr: errStub}
		onError = WithHandlerError(func(c Context, stage HandlerErrorStage, err error) {
			if c != ctx || err == nil || (stage == HandlerResponseError && !errors.Is(err, errStub)) {
				t.Fatal("wrong callback arguments", stage, err)
			}
			stages = append(stages, stage)
		})
		both = Handle(func(Context, *handlerInput, *handlerOutput) { calls++ }, onError)
	)
	both(ctx)
	Handle(func(Context, *handlerInput, NoResponse) { calls++ }, onError)(ctx)
	if calls != 0 || len(ctx.replies) != 0 || !slices.Equal(stages, []HandlerErrorStage{HandlerParseError, HandlerParseError}) {
		t.Fatal("parse error did not stop delivery", calls, ctx.replies, stages)
	}
	ctx.message = []byte(`{}`)
	both(ctx)
	Handle(func(Context, NoRequest, *handlerOutput) { calls++ }, onError)(ctx)
	if calls != 2 || len(ctx.replies) != 2 || !slices.Equal(stages[2:], []HandlerErrorStage{HandlerResponseError, HandlerResponseError}) {
		t.Fatal("unexpected response attempts", calls, ctx.replies, stages)
	}
}

func TestHandlePanicAndReset(t *testing.T) {
	var (
		calls int
		ctx   = &handlerContext{request: &request{node: newTestNode(t), message: []byte(`{"ID":1,"Items":[2]}`)}}
		fn    = Handle(func(_ Context, req *handlerInput, res *handlerOutput) {
			calls++
			if calls == 1 {
				res.Meta = map[string]string{"secret": "value"}
				panic("handler failure")
			}
			if req.ID != 0 || req.Items != nil || res.Meta != nil {
				t.Fatal("stale fields after handler panic")
			}
		})
	)
	func() {
		defer func() {
			if got := recover(); got != "handler failure" {
				t.Fatal("panic did not propagate", got)
			}
		}()
		fn(ctx)
	}()
	ctx.message = []byte(`{}`)
	fn(ctx)
	if len(ctx.replies) != 1 || calls != 2 {
		t.Fatal(calls, ctx.replies)
	}
}

func TestHandleAsyncNoPool(t *testing.T) {
	var (
		inputs  []*handlerInput
		outputs []*handlerOutput
		ctx     = &handlerContext{request: &request{node: newTestNode(t), message: []byte("invalid")}}
		fn      = Handle(func(_ Context, req *handlerInput, res *handlerOutput) {
			inputs = append(inputs, req)
			outputs = append(outputs, res)
			res.Code = req.ID
		}, Async, NoPool, WithHandlerError(func(_ Context, stage HandlerErrorStage, err error) { t.Fatal(stage, err) }))
	)
	fn(ctx)
	if ctx.task == nil || len(inputs) != 0 || len(ctx.replies) != 0 {
		t.Fatal("work escaped the scheduled task")
	}
	ctx.message = []byte(`{"ID":42}`)
	ctx.task(ctx)
	ctx.message = []byte{}
	fn(ctx)
	ctx.task(ctx)
	if len(inputs) != 2 || inputs[0] == inputs[1] || outputs[0] == outputs[1] || inputs[0].ID != 42 || outputs[0].Code != 42 || outputs[1].Code != 0 {
		t.Fatal("NoPool did not preserve independent messages")
	}
}

func TestHandleCombinedFlags(t *testing.T) {
	var (
		allocs float64
		input  *handlerInput
		output *handlerOutput
		ctx    = &handlerContext{request: &request{message: []byte{}}, replies: make([]int, 0, 1)}
		fn     = Handle(func(_ Context, req *handlerInput, res *handlerOutput) {
			input, output = req, res
			req.ID, res.Code = 41, 42
		}, Async|NoPool)
	)
	fn(ctx)
	if ctx.task == nil || input != nil {
		t.Fatal("combined flags did not schedule the handler")
	}
	ctx.task(ctx)
	if input == nil || output == nil || input.ID != 41 || output.Code != 42 {
		t.Fatal("combined flags did not preserve the messages")
	}
	// Both pointers escape. A single allocation would keep the response alive
	// while the caller retains only the request, or vice versa.
	allocs = testing.AllocsPerRun(100, func() {
		ctx.replies = ctx.replies[:0]
		ctx.task(ctx)
	})
	if allocs < 2 {
		t.Fatalf("expected independent request and response allocations, got %.2f", allocs)
	}
}

func TestHandlerPoolByType(t *testing.T) {
	type pair = messagePair[handlerInput, handlerOutput]
	var (
		wg    sync.WaitGroup
		pools [32]*sync.Pool
	)
	for i := range pools {
		wg.Go(func() { pools[i] = handlerPool[pair]() })
	}
	wg.Wait()
	for _, pool := range pools {
		if pool != pools[0] {
			t.Fatal("concurrent registrations created separate pools")
		}
	}
	if pools[0] == handlerPool[messagePair[handlerOutput, handlerInput]]() ||
		pools[0] == handlerPool[handlerInput]() {
		t.Fatal("distinct storage types shared a pool")
	}
}

func TestHandleAsyncActorReply(t *testing.T) {
	var (
		actor    *Actor
		n        = newTestNode(t, WithCodec(proto.DefaultCodec))
		replies  = make(chan int64, 1)
		deferred = make(chan struct{})
		post     = make(chan int32, 1)
	)
	n.router.SetPostRouteHandler(func(ctx Context) {
		if ctx.(*request).pid != "" {
			post <- ctx.Seq()
		}
	})
	n.Proxy().RouteGroup().Middleware(func(m *Middleware, ctx Context) {
		ctx.SetValue("user", ctx.UID())
		ctx.Defer(func() { t.Error("outer defer survived the async handoff") })
		m.Next(ctx)
	}).AddRouteHandler(actorReplyRoute, Handle(func(ctx Context, req *wrapperspb.Int64Value, res *wrapperspb.Int64Value) {
		ctx.Defer(func() { close(deferred) })
		res.Value = req.Value + ctx.GetValue("user").(int64)
	}, Async), StatefulRoute)
	if stateful, ok := n.router.CheckRouteStateful(actorReplyRoute); !stateful || !ok {
		t.Fatal("route options were not preserved")
	}
	setWorking(n)
	actor = newActorReplyRegressionActor(t, n, "typed", map[int32]RouteHandler{
		actorReplyRoute: Handle(func(ctx Context, req *wrapperspb.Int64Value, _ NoResponse) {
			if ctx.Seq() != actorReplySeq || ctx.Route() != actorReplyRoute {
				t.Error("response metadata changed")
			}
			replies <- req.Value
		}),
	})
	if err := actor.Push(actorReplyUID, &cluster.Message{Route: actorReplyRoute, Seq: actorReplySeq, Data: wrapperspb.Int64(9)}); err != nil {
		t.Fatal(err)
	}
	n.router.handle(waitActorReplyRegression(t, n.router.receive()))
	if got := waitActorReplyRegression(t, replies); got != actorReplyUID+9 {
		t.Fatal("wrong reply", got)
	}
	waitActorReplyRegression(t, deferred)
	if seq := waitActorReplyRegression(t, post); seq != actorReplySeq {
		t.Fatal("wrong post-route sequence", seq)
	}
}

func TestHandleConcurrentCalls(t *testing.T) {
	var (
		wg sync.WaitGroup
		n  = newTestNode(t)
		fn = Handle(func(c Context, req *handlerInput, res *handlerOutput) {
			res.Code = req.ID + int(c.UID())
		})
	)
	for i := range 16 {
		wg.Go(func() {
			ctx := &handlerContext{request: &request{node: n, uid: int64(i), message: []byte(`{"ID":3}`)}}
			for range 100 {
				ctx.replies = ctx.replies[:0]
				fn(ctx)
				if len(ctx.replies) != 1 || ctx.replies[0] != i+3 {
					t.Error("mixed deliveries", ctx.replies)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestRequestLateStageAfterReuse(t *testing.T) {
	var (
		next    *request
		current int32
		n       = newTestNode(t)
		r       = &request{node: n}
		first   = r.incrVersion()
		task    = r.incrVersion()
	)
	// Force immediate reuse even if sync.Pool discards the released request.
	n.reqPool = &sync.Pool{New: func() any { return r }}
	r.compareVersionRecycle(task)
	next = n.reqPool.Get().(*request)
	current = next.incrVersion()
	next.route = 19
	next.Defer(func() { t.Error("old stage executed the new request's defer") })
	r.compareVersionExecDefer(first)
	r.compareVersionRecycle(first)
	if next.route != 19 || next.loadVersion() != current {
		t.Fatal("old stage released the new request")
	}
	next.compareVersionRecycle(current)
}

func TestHandlePooledAllocations(t *testing.T) {
	// Use an empty packet and a preallocated reply recorder to isolate the adapter.
	var (
		ctx = &handlerContext{request: &request{message: []byte{}}, replies: make([]int, 0, 1)}
		fn  = Handle(func(_ Context, req *handlerInput, res *handlerOutput) {
			res.Code = req.ID + 1
		})
		allocs = testing.AllocsPerRun(1000, func() {
			ctx.replies = ctx.replies[:0]
			fn(ctx)
		})
	)
	if allocs >= 1 || !slices.Equal(ctx.replies, []int{1}) {
		t.Fatalf("pooled handler allocated %.2f objects per call, replies %v", allocs, ctx.replies)
	}
}
