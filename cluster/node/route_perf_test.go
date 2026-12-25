package node

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/encoding/proto"
	"github.com/dobyte/due/v2/errors"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func TestActorLocalPayloadOwnership(t *testing.T) {
	var (
		n     = newTestNode(t, WithCodec(proto.DefaultCodec))
		actor = &Actor{scheduler: n.scheduler, pid: "room/1"}
	)
	for _, size := range []int{0, 8, 4096, maxPooledPayload - 4, maxPooledPayload} {
		var (
			got   wrapperspb.BytesValue
			req   *request
			input = wrapperspb.Bytes(bytes.Repeat([]byte{42}, size))
		)
		raw, err := proto.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		if err := actor.Push(42, &cluster.Message{Route: 1, Data: input}); err != nil {
			t.Fatal(err)
		}
		clear(input.Value)
		req = waitActorReplyRegression(t, n.router.receive())
		if _, pooled := req.message.(*buffer.Bytes); pooled != (len(raw) > 0 && len(raw) <= maxPooledPayload) {
			t.Errorf("unexpected storage for %d encoded bytes", len(raw))
		}
		if err := req.Parse(&got); err != nil || len(got.Value) != size || (size > 0 && got.Value[0] != 42) {
			t.Error("queued payload changed", size, err)
		}
		req.release()
	}
	if err := actor.Deliver(42, &cluster.Message{Data: wrapperspb.String("\xff")}); err == nil {
		t.Fatal("expected an encoding error before enqueue")
	}
	n.router.close()
	if err := actor.Push(42, &cluster.Message{Data: wrapperspb.Int64(1)}); !errors.Is(err, errors.ErrQueueClosed) {
		t.Fatal("expected a closed queue", err)
	}
}

func TestActorLocalPayloadFallback(t *testing.T) {
	var (
		codec = &stubCodec{inner: proto.DefaultCodec, marshalErr: errStub}
		msg   = wrapperspb.Int64(42)
	)
	for _, n := range []*Node{
		newTestNode(t, WithCodec(codec)),
		newTestNode(t, WithCodec(proto.DefaultCodec), WithEncryptor(&stubEncryptor{encryptErr: errStub})),
	} {
		actor := &Actor{scheduler: n.scheduler}
		if _, err := actor.packLocal(msg); !errors.Is(err, errStub) {
			t.Fatal("custom codec or encryptor was bypassed", err)
		}
		data, err := actor.packLocal([]byte("raw"))
		if raw, ok := data.([]byte); err != nil || !ok || string(raw) != "raw" {
			t.Fatal("raw payload changed", err)
		}
	}
}

func TestHookSnapshotStorage(t *testing.T) {
	n := newTestNode(t)
	for _, test := range []struct {
		data   any
		pooled bool
	}{
		{[]byte("data"), true},
		{buffer.NewBytes([]byte("data")), true},
		{buffer.NewNocopyBuffer([]byte("da"), []byte("ta")), false},
		{make([]byte, maxPooledPayload+1), false},
		{[]byte{}, false},
	} {
		var (
			r     = &request{node: n, message: test.data, plaintext: []byte("plain")}
			hook  = r.clone(true)
			other = r.Clone().(*request)
		)
		if _, ok := hook.message.(*buffer.Bytes); ok != test.pooled {
			t.Errorf("unexpected snapshot storage for %T", test.data)
		}
		if _, ok := other.message.([]byte); !ok || other.routeHook {
			t.Fatal("public clone changed")
		}
		switch src := r.message.(type) {
		case []byte:
			clear(src)
		case buffer.Buffer:
			src.VisitBytes(func(part []byte) bool { clear(part); return true })
		}
		clear(r.plaintext)
		r.release()
		if string(hook.plaintext) != "plain" {
			t.Error("shared plaintext")
		}
		if msg, ok := hook.message.(*buffer.Bytes); ok && string(msg.Bytes()) != "data" {
			t.Error("snapshot shared the incoming bytes")
		}
		hook.release()
		other.release()
	}
}

func TestRequestTaskConcurrentReuse(t *testing.T) {
	const workers, rounds = 8, 200
	var (
		wg       sync.WaitGroup
		finished atomic.Int32
		n        = newTestNode(t)
	)
	n.router.SetPostRouteHandler(func(c Context) {
		if c.UID() != int64(c.Seq())+1 {
			t.Error("task ran on the wrong request")
		}
		finished.Add(1)
	})
	setWorking(n)
	for i := range workers {
		wg.Go(func() {
			fn := func(c Context) { c.(*request).uid = int64(i + 1) }
			for range rounds {
				var (
					r       = n.reqPool.Get().(*request)
					version = r.incrVersion()
				)
				r.seq = int32(i)
				r.Task(fn)
				r.compareVersionExecDefer(version)
				r.compareVersionRecycle(version)
			}
		})
	}
	wg.Wait()
	waitActorReady(t, func() bool { return n.counter.Load() == 0 })
	if finished.Load() != workers*rounds {
		t.Fatal("lost task completions", finished.Load())
	}
}
