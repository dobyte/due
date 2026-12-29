package memory

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dobyte/due/v2/limiter"
)

func newEvictMaker(t *testing.T) *Maker {
	t.Helper()

	maker := NewMaker(WithCleanupInterval(time.Hour))
	t.Cleanup(func() { _ = maker.Close() })

	return maker
}

func TestDimensionShardBoundary(t *testing.T) {
	var (
		wg   sync.WaitGroup
		m    = newEvictMaker(t)
		rule = limiter.Rule{Quota: 1, Period: time.Hour, Burst: 1}
	)
	for _, scene := range []string{"first", "second"} {
		l, err := m.Make(scene, rule)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{31, 32, 33, 256} {
			key := strings.Repeat("a", n)
			if r, err := l.Allow(t.Context(), key); err != nil || !r.Allowed {
				t.Fatal(n, scene, r, err)
			}
			for range 8 {
				wg.Go(func() {
					r, err := l.Allow(t.Context(), strings.Clone(key))
					if err != nil || r.Allowed {
						t.Errorf("dimension %d in %s: lost bucket: %v", n, scene, err)
					}
				})
			}
		}
	}
	wg.Wait()
	if n := bucketCount(m); n != 8 {
		t.Fatalf("got %d buckets for 8 scene/dimension pairs", n)
	}
}

func bucketCount(maker *Maker) int {
	total := 0

	for _, s := range maker.shards {
		s.mu.RLock()
		total += len(s.buckets)
		s.mu.RUnlock()
	}

	return total
}

func TestMaker_Evict(t *testing.T) {
	var (
		ctx   = context.Background()
		maker = newEvictMaker(t)
	)

	l, err := maker.Make("evict", limiter.Rule{Quota: 10, Period: time.Second, Burst: 10})
	if err != nil {
		t.Fatal(err)
	}

	ml := l.(*Limiter)

	for _, key := range []string{"expired", "active"} {
		if _, err = ml.Allow(ctx, key); err != nil {
			t.Fatal(err)
		}
	}

	var (
		expiredKey = bucketKey{scene: ml.scene, dimension: "expired"}
		activeKey  = bucketKey{scene: ml.scene, dimension: "active"}
	)

	expiredShard := maker.shards[shortShardIndex(expiredKey)]
	expiredShard.mu.RLock()
	expiredBucket := expiredShard.buckets[expiredKey]
	expiredShard.mu.RUnlock()
	if expiredBucket == nil {
		t.Fatal("expired bucket was not created")
	}

	expiredBucket.lastSeen.Store(time.Now().Add(-time.Hour).UnixNano())

	maker.evict()

	expiredShard.mu.RLock()
	_, ok := expiredShard.buckets[expiredKey]
	expiredShard.mu.RUnlock()
	if ok {
		t.Fatal("expired bucket was not removed")
	}

	activeShard := maker.shards[shortShardIndex(activeKey)]
	activeShard.mu.RLock()
	_, ok = activeShard.buckets[activeKey]
	activeShard.mu.RUnlock()
	if !ok {
		t.Fatal("active bucket was removed")
	}
}

func TestMaker_EvictBatch(t *testing.T) {
	var (
		ctx   = context.Background()
		maker = newEvictMaker(t)
		total = evictScanBatchSize + 50
	)

	l, err := maker.Make("evict-batch", limiter.Rule{Quota: 10, Period: time.Second, Burst: 10})
	if err != nil {
		t.Fatal(err)
	}

	for i := range total {
		if _, err = l.Allow(ctx, strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}

	old := time.Now().Add(-time.Hour).UnixNano()
	for _, s := range maker.shards {
		s.mu.RLock()
		for _, b := range s.buckets {
			b.lastSeen.Store(old)
		}
		s.mu.RUnlock()
	}

	maker.evict()

	count := 0
	for _, s := range maker.shards {
		s.mu.RLock()
		count += len(s.buckets)
		s.mu.RUnlock()
	}

	if count != 0 {
		t.Fatalf("expect all buckets to be evicted, got: %d", count)
	}
}

func TestMaker_EvictCursor(t *testing.T) {
	var (
		ctx   = context.Background()
		maker = newEvictMaker(t)
		total = 20_000
	)

	l, err := maker.Make("evict-cursor", limiter.Rule{Quota: 10, Period: time.Second, Burst: 10})
	if err != nil {
		t.Fatal(err)
	}

	for i := range total {
		if _, err = l.Allow(ctx, strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}

	old := time.Now().Add(-time.Hour).UnixNano()
	for _, s := range maker.shards {
		s.mu.RLock()
		for _, b := range s.buckets {
			b.lastSeen.Store(old)
		}
		s.mu.RUnlock()
	}

	maker.evict()

	remaining := bucketCount(maker)
	if remaining == 0 {
		t.Fatal("expect only a bounded batch to be evicted in one pass")
	}

	for range shardCount {
		if remaining == 0 {
			break
		}

		maker.evict()
		remaining = bucketCount(maker)
	}

	if remaining != 0 {
		t.Fatalf("expect all buckets to be evicted after cursor passes, got: %d", remaining)
	}
}

func TestMaker_EvictConcurrent(t *testing.T) {
	var (
		ctx   = context.Background()
		maker = newEvictMaker(t)
		wait  sync.WaitGroup
	)

	l, err := maker.Make("evict-concurrent", limiter.Rule{Quota: 1000, Period: time.Hour, Burst: 1000})
	if err != nil {
		t.Fatal(err)
	}

	wait.Add(2)

	go func() {
		defer wait.Done()

		for i := range 1000 {
			_, _ = l.Allow(ctx, strconv.Itoa(i))
		}
	}()

	go func() {
		defer wait.Done()

		for range 100 {
			maker.evict()
		}
	}()

	wait.Wait()
}

// evict performs one bounded pass for callers measuring individual cleanup batches.
func (m *Maker) evict() {
	m.sweep(1)
}

func TestSweepExpiredBacklog(t *testing.T) {
	const count = 100000
	var (
		maker = newEvictMaker(t)
		ctx   = t.Context()
	)
	l, err := maker.Make("sweep", limiter.Rule{Quota: 1, Period: time.Hour, Burst: 1})
	if err != nil {
		t.Fatal(err)
	}
	for i := range count {
		if _, err = l.Allow(ctx, strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range maker.shards {
		s.mu.Lock()
		for _, b := range s.buckets {
			b.lastSeen.Store(0)
		}
		s.cursor = len(s.keys) / 2
		s.mu.Unlock()
	}
	if result, err := l.Allow(ctx, "0"); err != nil || result.Allowed {
		t.Fatalf("hot key before sweep: %v %v", result, err)
	}
	maker.sweep(maxEvictPasses)
	if n := bucketCount(maker); n != 1 {
		t.Fatalf("remaining buckets: %d", n)
	}
	if result, err := l.Allow(ctx, "0"); err != nil || result.Allowed {
		t.Fatalf("hot key after sweep: %v %v", result, err)
	}
}

func TestSweepBoundsWorkAndStops(t *testing.T) {
	var (
		maker = newEvictMaker(t)
		s     = maker.shards[0]
		now   = time.Now().UnixNano()
	)
	for i := range 3 * evictScanBatchSize {
		var (
			k = bucketKey{dimension: strconv.Itoa(i)}
			b = &bucket{ttl: time.Hour}
		)
		b.touch(now)
		b.touch(0)
		s.keys = append(s.keys, k)
		s.buckets[k] = b
	}
	maker.sweep(maxEvictPasses)
	if s.cursor != evictScanBatchSize || len(s.keys) != 3*evictScanBatchSize {
		t.Fatal("active shard was rescanned or evicted")
	}
	for _, b := range s.buckets {
		b.lastSeen.Store(0)
	}
	maker.sweep(2)
	if len(s.keys) != evictScanBatchSize {
		t.Fatalf("remaining after two passes: %d", len(s.keys))
	}
	if err := maker.Close(); err != nil {
		t.Fatal(err)
	}
	maker.sweep(maxEvictPasses)
	if len(s.keys) != evictScanBatchSize {
		t.Fatal("cleanup after close")
	}
}

func TestSweepIdleLargeShard(t *testing.T) {
	var (
		m      = newEvictMaker(t)
		s      = m.shards[0]
		old    = s.buckets
		key    = bucketKey{dimension: "new"}
		active = &bucket{ttl: time.Hour}
	)
	for i := range releaseThreshold {
		k := bucketKey{dimension: strconv.Itoa(i)}
		s.keys = append(s.keys, k)
		s.buckets[k] = &bucket{ttl: time.Hour}
	}
	m.sweep(maxEvictPasses)
	if len(s.buckets) != 0 || !s.large {
		t.Fatal("expected deferred reclamation")
	}
	active.touch(time.Now().UnixNano())
	s.buckets[key] = active
	s.keys = append(s.keys, key)
	m.sweep(maxEvictPasses)
	if s.buckets[key] != active || old[key] != active {
		t.Fatal("replaced map during renewed activity")
	}
	active.lastSeen.Store(0)
	m.sweep(maxEvictPasses)
	m.sweep(maxEvictPasses)
	old[key] = active
	if len(s.buckets) != 0 || s.large || s.keys != nil {
		t.Fatal("empty shard retained its peak allocation")
	}
}

func TestSparseSweepRotation(t *testing.T) {
	const size = 12 * evictScanBatchSize
	var (
		m   = newEvictMaker(t)
		s   = m.shards[0]
		now = time.Now().UnixNano()
	)
	for i := range size {
		var (
			k = bucketKey{dimension: strconv.Itoa(i)}
			b = &bucket{ttl: time.Hour}
		)
		if i%10 != 0 {
			b.touch(now)
		}
		s.keys = append(s.keys, k)
		s.buckets[k] = b
	}
	m.sweep(maxEvictPasses)
	if s.cursor <= evictScanBatchSize || s.cursor > size/scanRotation {
		t.Fatalf("sparse scan cursor: %d", s.cursor)
	}
	for range scanRotation - 1 {
		m.sweep(maxEvictPasses)
	}
	if n := len(s.buckets); n != size-(size+9)/10 {
		t.Fatalf("live keys: %d", n)
	}
	for _, b := range s.buckets {
		if b.lastSeen.Load() != now {
			t.Fatal("expired key remained")
		}
	}
}

func TestSparseCompactionPreservesBuckets(t *testing.T) {
	var (
		wg        sync.WaitGroup
		m         = newEvictMaker(t)
		ctx       = t.Context()
		originals = make(map[bucketKey]*bucket)
	)
	l, err := m.Make("compact", limiter.Rule{Quota: 1, Period: time.Hour, Burst: 1})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 128 {
		if r, err := l.Allow(ctx, strconv.Itoa(i)); err != nil || !r.Allowed {
			t.Fatal(i, r, err)
		}
	}
	for _, s := range m.shards {
		if len(s.keys) == 0 {
			t.Fatal("expected a live key in every shard")
		}
		// Simulate the retained capacity of a shard after mass expiration.
		s.large = true
		keys := make([]bucketKey, len(s.keys), releaseThreshold)
		copy(keys, s.keys)
		s.keys = keys
		for k, b := range s.buckets {
			originals[k] = b
		}
	}
	m.sweep(maxEvictPasses)
	for _, s := range m.shards {
		if !s.sparse || cap(s.keys) != releaseThreshold {
			t.Fatal("compacted on first low observation")
		}
	}
	wg.Go(func() {
		for range 50 {
			for key := range originals {
				if r, err := l.Allow(ctx, key.dimension); err != nil || r.Allowed {
					t.Errorf("active key reset: %v %v", r, err)
					return
				}
			}
		}
	})
	for left := shardCount; left > 0; {
		m.sweep(maxEvictPasses)
		left = max(0, left-maxCompactions)
		large := 0
		for _, s := range m.shards {
			if s.large {
				large++
			}
		}
		if large != left {
			t.Errorf("remaining large shards %d, want %d", large, left)
		}
	}
	wg.Wait()
	for k, b := range originals {
		s := m.shards[shortShardIndex(k)]
		if s.buckets[k] != b || cap(s.keys) >= releaseThreshold {
			t.Fatal("lost active bucket or retained oversized slice")
		}
		if r, err := l.Allow(ctx, k.dimension); err != nil || r.Allowed {
			t.Fatal("tokens reset", r, err)
		}
	}
}

func TestTrimResetsLowOccupancyAndKeepsCursor(t *testing.T) {
	var (
		s    = shard{large: true, buckets: make(map[bucketKey]*bucket), cursor: 1}
		left = maxCompactions
	)
	for i := range evictScanBatchSize + 1 {
		key := bucketKey{dimension: strconv.Itoa(i)}
		s.keys = append(s.keys, key)
		s.buckets[key] = &bucket{}
	}
	s.sparse = true
	s.trim(&left)
	if s.sparse || left != maxCompactions {
		t.Fatal("growth did not interrupt low occupancy")
	}
	for _, key := range s.keys[2:] {
		delete(s.buckets, key)
	}
	s.keys = s.keys[:2]
	s.trim(&left)
	if !s.sparse || left != maxCompactions {
		t.Fatal("premature shrink")
	}
	s.trim(&left)
	if left != maxCompactions-1 || s.cursor != 1 || s.keys[1].dimension != "1" || s.large || s.sparse {
		t.Fatal("unexpected state after compaction")
	}
}
