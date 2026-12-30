package queue_test

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
)

func TestWriteUntilIgnoresBusinessTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			rw   sync.RWMutex
			q    = queue.NewQueue[int](1, 10*time.Millisecond, &rw)
			done = make(chan error, 1)
			stop = make(chan struct{})
		)
		defer q.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := q.Write(1); err != nil {
			t.Fatal(err)
		}
		if err := q.WriteContext(ctx, 2, stop); err != errors.ErrWriteTimeout {
			t.Fatalf("business write returned %v", err)
		}
		go func() { done <- q.WriteUntil(ctx, 3, stop) }()
		synctest.Wait()
		time.Sleep(100 * time.Millisecond)
		if got := <-q.Read(); got != 1 {
			t.Fatal(got)
		}
		q.Done(false)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		go func() { done <- q.WriteUntil(ctx, 4, stop) }()
		synctest.Wait()
		close(stop)
		if err := <-done; err != errors.ErrQueueClosed {
			t.Fatal(err)
		}
		if err := q.WriteUntil(ctx, 5, nil); err != context.DeadlineExceeded {
			t.Fatal(err)
		}
		if got := <-q.Read(); got != 3 {
			t.Fatal(got)
		}
		q.Done(true)
	})
}

// waitSignal waits for sig and fails the test with msg when it does not arrive within a second.
func waitSignal(t *testing.T, sig <-chan struct{}, msg string) {
	t.Helper()

	select {
	case <-sig:
	case <-time.After(time.Second):
		t.Fatal(msg)
	}
}

func TestTryWrite(t *testing.T) {
	var (
		rw sync.RWMutex
		q  = queue.NewQueue[int](1, time.Hour, &rw)
	)
	rw.Lock()
	ok, err := q.TryWrite(1)
	rw.Unlock()
	if ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := q.TryWrite(2); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := q.TryWrite(3); ok || err != nil || <-q.Read() != 2 {
		t.Fatal("full queue accepted a second element", ok, err)
	}
	q.Done(true)
	if ok, err := q.TryWrite(4); ok || err != errors.ErrQueueHanged {
		t.Fatal(ok, err)
	}
	q.Close()
	if ok, err := q.TryWrite(5); ok || err != errors.ErrQueueClosed {
		t.Fatal(ok, err)
	}
}

// TestQueue_WriteAndRead verifies queue write, read and data acknowledgement.
func TestQueue_WriteAndRead(t *testing.T) {
	q := queue.NewQueue[int](4, 0)

	for i := range 4 {
		if err := q.Write(i); err != nil {
			t.Fatalf("write data failed, err: %v", err)
		}
	}

	for i := range 4 {
		v, ok := <-q.Read()
		if !ok {
			t.Fatal("the queue channel is closed unexpectedly")
		}

		if v != i {
			t.Fatalf("the data is out of order, expect: %d, actual: %d", i, v)
		}

		q.Done(false)
	}

	q.Close()

	sig := make(chan struct{})
	go func() {
		q.Wait()
		close(sig)
	}()

	waitSignal(t, sig, "wait did not return after the queue is closed")
}

// TestQueue_WriteWithExternalLock verifies write and close when reusing the caller's read-write lock.
func TestQueue_WriteWithExternalLock(t *testing.T) {
	q := queue.NewQueue[int](2, 0, &sync.RWMutex{})

	if err := q.Write(1); err != nil {
		t.Fatalf("write data failed, err: %v", err)
	}

	v, ok := <-q.Read()
	if !ok {
		t.Fatal("the queue channel is closed unexpectedly")
	}

	if v != 1 {
		t.Fatalf("the data is out of order, expect: 1, actual: %d", v)
	}

	q.Done(false)
	q.Close()
}

// TestQueue_WriteTimeout verifies the timeout behavior of a non-blocking write when the queue is full.
func TestQueue_WriteTimeout(t *testing.T) {
	q := queue.NewQueue[int](1, 10*time.Millisecond)

	if err := q.Write(1); err != nil {
		t.Fatalf("write data failed, err: %v", err)
	}

	if err := q.Write(2); !errors.Is(err, errors.ErrWriteTimeout) {
		t.Fatalf("write data expect ErrWriteTimeout, actual: %v", err)
	}

	q.Close()
}

// TestQueue_WriteBlock verifies that a blocking write ignores the timeout and succeeds once the consumer frees space.
func TestQueue_WriteBlock(t *testing.T) {
	q := queue.NewQueue[int](1, 10*time.Millisecond)

	if err := q.Write(1); err != nil {
		t.Fatalf("write data failed, err: %v", err)
	}

	sig := make(chan struct{})

	go func() {
		if err := q.Write(2, true); err != nil {
			t.Errorf("write data failed, err: %v", err)
		}

		close(sig)
	}()

	select {
	case <-sig:
		t.Fatal("the blocking write did not wait for the free space")
	case <-time.After(50 * time.Millisecond):
	}

	if v, _ := <-q.Read(); v != 1 {
		t.Fatalf("the data is out of order, expect: 1, actual: %d", v)
	}

	q.Done(false)

	waitSignal(t, sig, "the blocking write did not return after the free space")

	if v, _ := <-q.Read(); v != 2 {
		t.Fatalf("the data is out of order, expect: 2, actual: %d", v)
	}

	q.Done(false)
	q.Close()
}

// TestQueue_Hang verifies that the queue hangs and releases the wait after the end signal is consumed.
func TestQueue_Hang(t *testing.T) {
	q := queue.NewQueue[any](4, 0)

	if err := q.Write(nil); err != nil {
		t.Fatalf("write sentinel data failed, err: %v", err)
	}

	v, ok := <-q.Read()
	if !ok {
		t.Fatal("the queue channel is closed unexpectedly")
	}

	q.Done(v == nil)

	sig := make(chan struct{})
	go func() {
		q.Wait()
		close(sig)
	}()

	waitSignal(t, sig, "wait did not return after the sentinel data is handled")

	if err := q.Write(1); !errors.Is(err, errors.ErrQueueHanged) {
		t.Fatalf("write data expect ErrQueueHanged, actual: %v", err)
	}

	q.Close()
}

// TestQueue_Closed verifies write rejection, repeated close and residual data cleaning after the queue is closed.
func TestQueue_Closed(t *testing.T) {
	q := queue.NewQueue[int](2, 0)

	if err := q.Write(1); err != nil {
		t.Fatalf("write data failed, err: %v", err)
	}

	q.Close()
	q.Close()

	if err := q.Write(2); !errors.Is(err, errors.ErrQueueClosed) {
		t.Fatalf("write data expect ErrQueueClosed, actual: %v", err)
	}

	var count int

	q.Clean(func(int) { count++ })

	if count != 1 {
		t.Fatalf("clean residual data failed, expect: 1, actual: %d", count)
	}
}

// TestTasker_CommitAndHandle verifies task commit, handling and wait group release.
func TestTasker_CommitAndHandle(t *testing.T) {
	tk := queue.NewTasker(4, 0)

	executed := make(chan struct{}, 2)

	wg, err := tk.Commit(func() { executed <- struct{}{} }, true)
	if err != nil {
		t.Fatalf("commit task failed, err: %v", err)
	}

	if wg == nil {
		t.Fatal("the wait group is nil in the waiting mode")
	}

	tk.Handle(<-tk.Read(), true)

	waitSignal(t, executed, "the task is not executed")

	sig := make(chan struct{})
	go func() {
		wg.Wait()
		close(sig)
	}()

	waitSignal(t, sig, "the wait group is not released after the task is handled")

	wg2, err := tk.Commit(func() { executed <- struct{}{} })
	if err != nil {
		t.Fatalf("commit task failed, err: %v", err)
	}

	if wg2 != nil {
		t.Fatal("the wait group is not nil in the non-waiting mode")
	}

	tk.Handle(<-tk.Read(), true)

	waitSignal(t, executed, "the task is not executed")

	tk.Close()
}

// TestTasker_Done verifies that the end signal hangs the queue and rejects subsequent task commits.
func TestTasker_Done(t *testing.T) {
	tk := queue.NewTasker(4, 0)

	if err := tk.Done(); err != nil {
		t.Fatalf("done failed, err: %v", err)
	}

	tk.Handle(<-tk.Read(), true)

	sig := make(chan struct{})
	go func() {
		tk.Wait()
		close(sig)
	}()

	waitSignal(t, sig, "wait did not return after the sentinel task is handled")

	if _, err := tk.Commit(func() {}); !errors.Is(err, errors.ErrQueueHanged) {
		t.Fatalf("commit task expect ErrQueueHanged, actual: %v", err)
	}

	tk.Close()
}

// TestTasker_Clean verifies that the wait group is released after unfinished tasks are cleaned.
func TestTasker_Clean(t *testing.T) {
	tk := queue.NewTasker(4, 0)

	wg, err := tk.Commit(func() { t.Error("the residual task should not be executed") }, true)
	if err != nil {
		t.Fatalf("commit task failed, err: %v", err)
	}

	if wg == nil {
		t.Fatal("the wait group is nil in the waiting mode")
	}

	tk.Close()
	tk.Clean()

	sig := make(chan struct{})
	go func() {
		wg.Wait()
		close(sig)
	}()

	waitSignal(t, sig, "the wait group is not released after the task is cleaned")
}

// A caller can start waiting after the task descriptor has already been reused.
func TestTaskerIndependentWaiters(t *testing.T) {
	var (
		workers sync.WaitGroup
		done    = make(chan struct{})
	)
	for range 8 {
		workers.Go(func() {
			var (
				calls  int
				active = queue.NewTasker(2, 0)
				closed = queue.NewTasker(1, 0)
			)
			defer active.Close()
			previous, err := closed.Commit(func() { t.Error("cleaned task executed") }, true)
			if err != nil || previous == nil {
				t.Errorf("commit before close: %v", err)
				return
			}
			closed.Close()
			closed.Clean()
			for i := range 64 {
				current, err := active.Commit(func() { calls++ }, true)
				if err != nil || current == nil || current == previous {
					t.Errorf("invalid waiter: %v", err)
					return
				}
				previous.Wait()
				if wait, err := active.Commit(func() { calls++ }); err != nil || wait != nil {
					t.Errorf("async commit: %v", err)
					return
				}
				active.Handle(<-active.Read(), true)
				active.Handle(<-active.Read(), true)
				if calls != 2*(i+1) {
					t.Errorf("unexpected task count %d", calls)
					return
				}
				previous = current
			}
			previous.Wait()
		})
	}
	go func() { workers.Wait(); close(done) }()
	waitSignal(t, done, "taskers shared a pending waiter")
}

func TestWriteContext(t *testing.T) {
	var (
		rw   sync.RWMutex
		q    = queue.NewQueue[int](1, 0, &rw)
		stop = make(chan struct{})
		done = make(chan error, 1)
	)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := q.WriteContext(ctx, 1, stop); err != nil {
		t.Fatal(err)
	}
	go func() { done <- q.WriteContext(ctx, 2, stop) }()
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	go func() { done <- q.WriteContext(t.Context(), 3, stop) }()
	close(stop)
	q.Close()
	if err := <-done; !errors.Is(err, errors.ErrQueueClosed) {
		t.Fatal(err)
	}
	if got := <-q.Read(); got != 1 {
		t.Fatal(got)
	}
	if _, ok := <-q.Read(); ok {
		t.Fatal("canceled write reached queue")
	}
	if err := q.WriteContext(t.Context(), 4, nil); !errors.Is(err, errors.ErrQueueClosed) {
		t.Fatal(err)
	}
}

func TestWriteContextTimeoutAndState(t *testing.T) {
	q := queue.NewQueue[int](1, 10*time.Millisecond)
	defer q.Close()
	if err := q.WriteContext(t.Context(), 1, nil); err != nil {
		t.Fatal(err)
	}
	if err := q.WriteContext(t.Context(), 2, nil); !errors.Is(err, errors.ErrWriteTimeout) {
		t.Fatal(err)
	}
	<-q.Read()
	q.Done(true)
	if err := q.WriteContext(t.Context(), 3, nil); !errors.Is(err, errors.ErrQueueHanged) {
		t.Fatal(err)
	}
}

func BenchmarkWriteContext(b *testing.B) {
	var (
		ctx  = b.Context()
		stop = make(chan struct{})
		q    = queue.NewQueue[int](1, time.Second)
	)
	defer q.Close()
	b.ReportAllocs()
	for b.Loop() {
		if err := q.WriteContext(ctx, 1, stop); err != nil {
			b.Fatal(err)
		}
		<-q.Read()
		q.Done(false)
	}
}
