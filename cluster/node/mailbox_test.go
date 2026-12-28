package node

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/queue"
	"github.com/dobyte/due/v2/errors"
)

// frozenSubscribers creates an ordered snapshot with no consuming dispatchers.
func frozenSubscribers(t *testing.T, n *Node, size int, timeout time.Duration) []*Actor {
	t.Helper()
	var (
		actors = make([]*Actor, size)
		entity = &eventEntity{actors: make(map[*Actor]struct{})}
	)
	for i := range actors {
		var (
			id = strconv.Itoa(i)
			a  = &Actor{
				opts:         &actorOptions{id: id, kind: "table"},
				pid:          "table/" + id,
				scheduler:    n.scheduler,
				rw:           &sync.RWMutex{},
				taskQueue:    queue.NewTasker(1, timeout),
				messageQueue: queue.NewQueue[Context](1, timeout),
			}
		)
		a.state.Store(started)
		n.scheduler.actors.Store(a.pid, a)
		actors[i] = a
		entity.actors[a] = struct{}{}
		t.Cleanup(func() { a.Destroy() })
	}
	entity.cached.Store(&actors)
	n.scheduler.events.Store(cluster.Connect, entity)
	return actors
}

func waitForMailboxWaits(t *testing.T, n *Node, want uint64) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if n.proxy.ActorQueueStats()["table"].Waits == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("expected %d waiting writes, got %+v", want, n.proxy.ActorQueueStats())
}

func TestEventFanoutDeliversReadyFirstAndJoins(t *testing.T) {
	var (
		n      = NewNode()
		actors = frozenSubscribers(t, n, 5, 0)
		done   = make(chan error, 1)
	)
	t.Cleanup(n.Destroy)
	for _, a := range actors[:4] {
		if err := a.Next(&event{node: n, uid: 1}); err != nil {
			t.Fatal(err)
		}
	}
	go func() { done <- (&event{node: n, event: cluster.Connect, uid: 2}).Next() }()
	waitForMailboxWaits(t, n, 4)
	if stats := n.proxy.ActorQueueStats()["table"]; stats.Queued != 5 || stats.Actors != 5 || stats.Capacity != 5 {
		t.Fatalf("ready subscriber was delayed: %+v", stats)
	}
	select {
	case <-done:
		t.Fatal("dispatch returned before all deliveries finished")
	default:
	}
	for _, a := range actors[:4] {
		c := <-a.messageQueue.Read()
		if c.UID() != 1 {
			t.Fatal("queued message was bypassed")
		}
		c.release()
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("retries did not finish")
	}
	for _, a := range actors {
		select {
		case c := <-a.messageQueue.Read():
			if c.UID() != 2 || c.loadVersion() != 1 {
				t.Fatalf("bad retry: uid %d version %d", c.UID(), c.loadVersion())
			}
			c.release()
		default:
			t.Fatal("missing clone")
		}
	}
}

func TestEventFanoutBoundsWorkersAndStops(t *testing.T) {
	var (
		n      = NewNode()
		limit  = cap(n.scheduler.eventWorkers) + 1
		actors = frozenSubscribers(t, n, limit*2, 0)
		done   = make(chan struct{})
	)
	t.Cleanup(n.Destroy)
	for _, a := range actors {
		if err := a.Next(&event{node: n}); err != nil {
			t.Fatal(err)
		}
	}
	n.wg.Go(func() { _ = (&event{node: n, event: cluster.Connect}).Next() })
	waitForMailboxWaits(t, n, uint64(limit))
	go func() { n.Destroy(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("node destroy did not interrupt pending deliveries")
	}
	if stats := n.proxy.ActorQueueStats()["table"]; stats.Failed != uint64(len(actors)) || stats.Timeouts != 0 || len(n.scheduler.eventWorkers) != 0 {
		t.Fatalf("missing failures or leaked helpers: %+v", stats)
	}
}

func TestMailboxTimeout(t *testing.T) {
	var (
		n    = NewNode()
		slow = frozenSubscribers(t, n, 1, time.Millisecond)[0]
	)
	t.Cleanup(n.Destroy)
	if err := slow.Next(&event{node: n}); err != nil {
		t.Fatal(err)
	}
	if err := (&event{node: n, event: cluster.Connect}).Next(); err != nil {
		t.Fatal(err)
	}
	if stats := n.proxy.ActorQueueStats()["table"]; stats.Failed != 1 || stats.Waits != 1 || stats.Timeouts != 1 {
		t.Fatalf("unexpected counters: %+v", stats)
	}
}

func TestMailboxActorDestroy(t *testing.T) {
	var (
		n       = NewNode()
		a       = frozenSubscribers(t, n, 1, 0)[0]
		done    = make(chan error, 1)
		stopped = make(chan bool, 1)
	)
	t.Cleanup(n.Destroy)
	if err := a.Next(&event{node: n}); err != nil {
		t.Fatal(err)
	}
	go func() {
		var (
			c   = &event{node: n}
			err = a.Next(c)
		)
		if c.loadVersion() != 0 || c.actor.Load() != nil {
			t.Error("failed transfer retained ownership")
		}
		c.release()
		done <- err
	}()
	waitForMailboxWaits(t, n, 1)
	go func() { stopped <- a.Destroy() }()
	select {
	case err := <-done:
		if !errors.Is(err, errors.ErrQueueClosed) {
			t.Fatalf("destroy returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("actor destroy blocked")
	}
	select {
	case ok := <-stopped:
		if !ok {
			t.Fatal("actor not destroyed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("actor did not stop")
	}
}
