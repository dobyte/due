package node

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dobyte/due/v2/errors"
)

// newTestScheduler creates a scheduler for testing (binding relation operations do not depend on a
// Node instance).
func newTestScheduler() *Scheduler {
	return newScheduler(nil)
}

// registerTestActor directly registers a started test actor to the scheduler.
func registerTestActor(s *Scheduler, kind, id string) *Actor {
	act := &Actor{
		opts:      &actorOptions{kind: kind, id: id},
		scheduler: s,
	}
	act.pid = kind + "/" + id
	act.state.Store(started)
	s.actors.Store(act.PID(), act)
	return act
}

func TestSchedulerBindAndLoadActor(t *testing.T) {
	s := newTestScheduler()
	registerTestActor(s, "room", "1")

	if err := s.bindActor(1001, "room", "1"); err != nil {
		t.Fatalf("bindActor failed: %v", err)
	}

	act, ok := s.loadActor(1001, "room")
	if !ok {
		t.Fatal("loadActor: actor not found")
	}
	if act.Kind() != "room" || act.ID() != "1" {
		t.Fatalf("loadActor: unexpected actor %s", act.PID())
	}

	if err := s.unbindActor(1001, "room"); err != nil {
		t.Fatalf("unbindActor failed: %v", err)
	}

	if _, ok = s.loadActor(1001, "room"); ok {
		t.Fatal("loadActor: actor should be unbound")
	}
}

func TestSchedulerBindActorFailed(t *testing.T) {
	s := newTestScheduler()

	if err := s.bindActor(0, "room", "1"); !errors.Is(err, errors.ErrIllegalOperation) {
		t.Fatalf("expect ErrIllegalOperation, got %v", err)
	}

	if err := s.bindActor(1001, "room", "1"); !errors.Is(err, errors.ErrNotFoundActor) {
		t.Fatalf("expect ErrNotFoundActor, got %v", err)
	}

	act := registerTestActor(s, "room", "1")
	act.state.Store(destroyed)

	if err := s.bindActor(1001, "room", "1"); !errors.Is(err, errors.ErrActorNotStarted) {
		t.Fatalf("expect ErrActorNotStarted, got %v", err)
	}
}

func TestSchedulerUnbindAllActor(t *testing.T) {
	s := newTestScheduler()
	act := registerTestActor(s, "room", "1")

	const uids = 1000
	for i := range uids {
		if err := s.bindActor(int64(i+1), "room", "1"); err != nil {
			t.Fatalf("bindActor failed: %v", err)
		}
	}

	s.unbindAllActor(act)

	for i := range uids {
		if _, ok := s.loadActor(int64(i+1), "room"); ok {
			t.Fatalf("uid %d should be unbound", i+1)
		}
	}

	total := 0
	for i := range s.shards {
		total += len(s.shards[i].relations)
	}
	if total != 0 {
		t.Fatalf("relations should be empty, got %d", total)
	}
}

func TestSchedulerConcurrentBindUnbind(t *testing.T) {
	s := newTestScheduler()
	registerTestActor(s, "room", "1")

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			base := int64(g*10000) + 1
			for i := range 5000 {
				uid := base + int64(i)
				if err := s.bindActor(uid, "room", "1"); err != nil {
					t.Errorf("bindActor failed: %v", err)
					return
				}
				if _, ok := s.loadActor(uid, "room"); !ok {
					t.Errorf("loadActor: actor not found, uid: %d", uid)
					return
				}
				if err := s.unbindActor(uid, "room"); err != nil {
					t.Errorf("unbindActor failed: %v", err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

// TestSchedulerBindActorRaceDestroy binds concurrently with destroy: after destroy completes, no
// binding pointing to a destroyed actor may remain in the scheduler.
func TestSchedulerBindActorRaceDestroy(t *testing.T) {
	for range 100 {
		s := newTestScheduler()
		act := registerTestActor(s, "room", "1")

		var wg sync.WaitGroup
		wg.Add(2)

		go func() {
			defer wg.Done()
			_ = s.bindActor(1001, "room", "1")
		}()

		go func() {
			defer wg.Done()
			act.state.CompareAndSwap(started, destroyed)
			s.unbindAllActor(act)
		}()

		wg.Wait()

		if _, ok := s.loadActor(1001, "room"); ok {
			t.Fatal("relations should not contain destroyed actor")
		}
	}
}

// BenchmarkSchedulerLoadActor simulates a real workload: 99% reading binding relations + 1%
// bind/unbind.
func BenchmarkSchedulerLoadActor(b *testing.B) {
	s := newTestScheduler()
	registerTestActor(s, "room", "1")

	const uids = 100000
	for i := range uids {
		if err := s.bindActor(int64(i)+1, "room", "1"); err != nil {
			b.Fatalf("bindActor failed: %v", err)
		}
	}

	var n atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			seq := n.Add(1)
			uid := seq%uids + 1
			if seq%100 == 0 {
				_ = s.unbindActor(uid, "room")
				_ = s.bindActor(uid, "room", "1")
			} else {
				_, _ = s.loadActor(uid, "room")
			}
		}
	})
}

func TestSchedulerRebindIndexes(t *testing.T) {
	var (
		s       = newTestScheduler()
		old     = registerTestActor(s, "room", "old")
		current = registerTestActor(s, "room", "new")
		player  = registerTestActor(s, "player", "1")
	)
	for i := range 1024 {
		uid := int64(i + 1)
		for _, act := range []*Actor{old, player, current, current} {
			if err := s.bindActor(uid, act.Kind(), act.ID()); err != nil {
				t.Fatal(err)
			}
		}
		if _, ok := old.binds.Load(uid); ok || s.doUnbindActor(uid, "room", old) {
			t.Fatal("previous actor retained or removed the new binding")
		}
		if _, ok := current.binds.Load(uid); !ok {
			t.Fatal("replacement is missing its reverse binding")
		}
		if err := s.unbindActor(uid, "room"); err != nil {
			t.Fatal(err)
		}
		if _, ok := current.binds.Load(uid); ok {
			t.Fatal("reverse binding survived unbind")
		}
		if got, _ := s.loadActor(uid, "player"); got != player {
			t.Fatal("other kind was removed")
		}
	}
}

func TestSchedulerConcurrentRebindDestroy(t *testing.T) {
	var (
		wg   sync.WaitGroup
		s    = newTestScheduler()
		old  = registerTestActor(s, "room", "old")
		next = registerTestActor(s, "room", "next")
	)
	const count = 128
	for i := range count {
		if err := s.bindActor(int64(i+1), "room", "old"); err != nil {
			t.Fatal(err)
		}
	}
	for _, act := range []*Actor{old, next, next} {
		wg.Go(func() {
			for i := range count {
				uid := int64(i + 1)
				if err := s.bindActor(uid, "room", act.ID()); err != nil && (act != old || !errors.Is(err, errors.ErrActorNotStarted)) {
					t.Error(err)
				}
				if i%2 == 0 {
					_ = s.unbindActor(uid, "room")
				}
			}
		})
	}
	wg.Go(func() {
		old.state.Store(destroyed)
		s.unbindAllActor(old)
	})
	wg.Wait()
	for i := range count {
		uid := int64(i + 1)
		current, bound := s.loadActor(uid, "room")
		_, retained := old.binds.Load(uid)
		_, indexed := next.binds.Load(uid)
		if retained || indexed != bound || (bound && current != next) || (i%2 == 1 && !bound) {
			t.Fatalf("inconsistent binding for uid %d: retained=%t bound=%t indexed=%t", uid, retained, bound, indexed)
		}
	}
}

func TestEventSnapshotMembership(t *testing.T) {
	var (
		wg     sync.WaitGroup
		both   []*Actor
		a      = &Actor{}
		b      = &Actor{}
		entity = newEventEntity(a)
		before = entity.snapshot()
	)
	entity.add(a)
	if &before[0] != &entity.snapshot()[0] {
		t.Fatal("duplicate subscription invalidated snapshot")
	}
	entity.add(b)
	both = entity.snapshot()
	entity.remove(a)
	if len(before) != 1 || before[0] != a || len(both) != 2 || !slices.Contains(both, a) || !slices.Contains(both, b) {
		t.Fatal("a published snapshot was mutated")
	}
	for range 4 {
		wg.Go(func() {
			for range 500 {
				got := entity.snapshot()
				if len(got) > 2 || !slices.Contains(got, b) {
					t.Error("lost permanent subscriber")
					return
				}
			}
		})
	}
	for range 500 {
		entity.add(a)
		entity.remove(a)
	}
	wg.Wait()
	if got := entity.snapshot(); len(got) != 1 || got[0] != b {
		t.Fatal("removed actor still subscribed")
	}
	entity.remove(b)
	if len(entity.snapshot()) != 0 {
		t.Fatal("last subscriber retained")
	}
}

func TestSchedulerSharedKindShard(t *testing.T) {
	const (
		uid  int64 = 1
		peer       = uid + relationShardNum
	)
	var (
		s      = newTestScheduler()
		first  = registerTestActor(s, "room", "1")
		second = registerTestActor(s, "room", "2")
		player = registerTestActor(s, "player", "1")
		shard  = s.shard(uid)
	)
	if err := s.bindActor(uid, "room", "1"); err != nil {
		t.Fatal(err)
	}
	if err := s.bindActor(peer, "room", "2"); err != nil {
		t.Fatal(err)
	}
	if err := s.bindActor(uid, "player", "1"); err != nil {
		t.Fatal(err)
	}
	s.unbindAllActor(first)
	if got, _ := s.loadActor(peer, "room"); got != second {
		t.Fatal("another user's binding was removed")
	}
	s.unbindAllActor(second)
	if _, ok := shard.relations["room"]; ok {
		t.Fatal("empty kind retained in shard")
	}
	if got, _ := s.loadActor(uid, "player"); got != player {
		t.Fatal("another kind was removed")
	}
}

func BenchmarkSchedulerBindingChurn(b *testing.B) {
	const users = 100000
	var (
		uid int64
		s   = newTestScheduler()
	)
	registerTestActor(s, "room", "1")
	for i := range users {
		if err := s.bindActor(int64(i+1), "room", "1"); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		uid = (uid + 7919) % users
		if err := s.unbindActor(uid+1, "room"); err != nil {
			b.Fatal(err)
		}
		if err := s.bindActor(uid+1, "room", "1"); err != nil {
			b.Fatal(err)
		}
	}
}
