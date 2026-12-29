// Package memory provides an in-process limiter backend.
//
// It implements the same token bucket semantics as the redis backend and is intended for
// single-process scenarios, tests and local degradation. Buckets are kept in a sharded map and
// expired buckets are evicted periodically.
package memory

import (
	"context"
	"hash/maphash"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/limiter"
)

const (
	shardCount = 32

	// evictScanBatchSize is the maximum number of buckets scanned per shard lock acquisition.
	evictScanBatchSize = 512
	maxEvictPasses     = 32
	// Aim to cover a stable shard in four sweeps even with few expirations.
	scanRotation     = 4
	releaseThreshold = 8 * evictScanBatchSize
	// Bound copying to at most 4096 live keys per sweep across all shards.
	maxCompactions  = 8
	evictWorkWindow = 2 * time.Millisecond
	evictPause      = 5 * time.Millisecond
)

// Maker is a memory limiter maker.
type Maker struct {
	opts      *options
	shards    [shardCount]*shard
	scenes    map[string]*sceneEntity
	scenesMu  sync.Mutex
	nextScene uint32
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closed    atomic.Bool
}

// sceneEntity holds the identifier and the rule of a named scene.
//
// A scene keeps the rule it was created with, so every limiter of the scene reports the bucket
// capacity and refill time that the shared bucket state actually uses.
type sceneEntity struct {
	id   uint32
	rule limiter.Rule
}

var _ limiter.Maker = (*Maker)(nil)

// NewMaker creates a memory limiter maker and starts the expired bucket cleanup.
//
// A cleanup interval of zero or less is clamped to the default of one minute. The cleanup
// goroutine stops when Close is called.
func NewMaker(opts ...Option) *Maker {
	o := defaultOptions()
	for _, opt := range opts {
		opt(o)
	}

	if o.cleanupInterval <= 0 {
		o.cleanupInterval = defaultCleanupInterval
	}

	m := &Maker{}
	m.opts = o
	m.scenes = make(map[string]*sceneEntity)
	m.ctx, m.cancel = context.WithCancel(context.Background())

	for i := range shardCount {
		m.shards[i] = &shard{buckets: make(map[bucketKey]*bucket)}
	}

	m.wg.Go(m.cleanup)

	return m
}

// Make creates a limiter for the named scene and rule.
//
// The name identifies the scene and must be stable for the lifetime of the maker. A scene keeps the
// rule it was created with, so creating it again with the same normalized rule reuses the existing
// bucket state, while a different rule reports [errors.ErrConflictLimiterRule].
func (m *Maker) Make(name string, rule limiter.Rule) (limiter.Limiter, error) {
	if m.closed.Load() {
		return nil, errors.ErrIllegalOperation
	}

	if name == "" {
		return nil, errors.ErrInvalidLimiterRule
	}

	normalized, err := rule.Normalize()
	if err != nil {
		return nil, err
	}

	scene, err := m.resolveScene(name, normalized)
	if err != nil {
		return nil, err
	}

	return &Limiter{
		maker: m,
		scene: scene.id,
		rate:  normalized.Rate(),
		burst: normalized.Burst,
		ttl:   normalized.TTL(),
	}, nil
}

// Close closes the maker and waits for the cleanup goroutine to exit.
func (m *Maker) Close() error {
	if m.closed.Swap(true) {
		return nil
	}

	m.cancel()
	m.wg.Wait()

	return nil
}

// resolveScene returns the entry of the named scene, assigning an identifier and the given rule when
// the scene is first seen. Creating an existing scene with a different rule reports
// [errors.ErrConflictLimiterRule] so that the reported capacity and refill time always match the
// shared bucket state.
//
// The prefix and name are joined once here, at Make time, instead of on every Allow call.
func (m *Maker) resolveScene(name string, rule limiter.Rule) (*sceneEntity, error) {
	key := name
	if m.opts.prefix != "" {
		key = m.opts.prefix + ":" + name
	}

	m.scenesMu.Lock()
	defer m.scenesMu.Unlock()

	if scene, ok := m.scenes[key]; ok {
		if scene.rule != rule {
			return nil, errors.ErrConflictLimiterRule
		}

		return scene, nil
	}

	m.nextScene++
	scene := &sceneEntity{id: m.nextScene, rule: rule}
	m.scenes[key] = scene

	return scene, nil
}

// cleanup evicts expired buckets periodically until the maker is closed.
func (m *Maker) cleanup() {
	ticker := time.NewTicker(m.opts.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.sweep(maxEvictPasses)
		}
	}
}

// sweep visits shards round-robin. Dense expiration extends the minimum
// scan budget, bounded by the initial population and the pass limit.
func (m *Maker) sweep(passes int) {
	var (
		remaining   [shardCount]scanBudget
		compactions = maxCompactions
		start       = time.Now()
		now         = start.UnixNano()
		deadline    = start.Add(evictWorkWindow)
	)
	for pass := range passes {
		more := false
		for i, s := range m.shards {
			if pass > 0 && remaining[i].left == 0 {
				continue
			}
			if m.ctx.Err() != nil {
				return
			}
			if passes > 1 && time.Now().After(deadline) {
				timer := time.NewTimer(evictPause)
				select {
				case <-m.ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
					deadline = time.Now().Add(evictWorkWindow)
				}
			}
			remaining[i] = m.evictShard(s, now, remaining[i], &compactions)
			more = more || remaining[i].left > 0
		}
		if !more {
			return
		}
	}
}

type scanBudget struct {
	left    int
	minimum int
}

// evictShard scans at most one batch under the lock.
func (m *Maker) evictShard(s *shard, now int64, budget scanBudget, compactions *int) scanBudget {
	var (
		scanned int
		removed int
	)
	s.mu.Lock()
	if budget.left == 0 {
		budget.left = len(s.keys)
		budget.minimum = (budget.left + scanRotation - 1) / scanRotation
		s.trim(compactions)
	}
	scanned = min(budget.left, evictScanBatchSize, len(s.keys))
	for range scanned {
		if s.cursor >= len(s.keys) {
			s.cursor = 0
		}
		key := s.keys[s.cursor]
		b := s.buckets[key]

		if now-b.lastSeen.Load() <= int64(b.ttl) {
			s.cursor++
			continue
		}

		last := len(s.keys) - 1
		if s.cursor != last {
			// Move the last key into the cursor; it is processed next.
			s.keys[s.cursor] = s.keys[last]
		}

		// Clear the tail so the deleted key string is not retained by the backing array.
		s.keys[last] = bucketKey{}
		s.keys = s.keys[:last]
		delete(s.buckets, key)
		removed++
	}

	if s.cursor >= len(s.keys) {
		s.cursor = 0
	}

	if len(s.keys) == 0 {
		s.keys = nil
	}
	s.mu.Unlock()
	budget.left -= scanned
	budget.minimum -= scanned
	if scanned == 0 || (budget.minimum <= 0 && removed*8 < scanned) {
		return scanBudget{}
	}
	return budget
}

// bucket returns the bucket for key, creating it when it does not exist.
// Refresh lastSeen while the shard still protects the lookup from eviction.
func (m *Maker) bucket(key bucketKey, l *Limiter) (*bucket, time.Time) {
	var (
		now time.Time
		b   *bucket
		s   *shard
	)
	// Keep the small FNV loop inline on the common short-key path.
	if len(key.dimension) < 32 {
		s = m.shards[shortShardIndex(key)]
	} else {
		hash := uint32(maphash.String(dimensionSeed, key.dimension)) ^ key.scene
		s = m.shards[hash%shardCount]
	}
	s.mu.RLock()
	b = s.buckets[key]
	if b != nil {
		now = time.Now()
		b.touch(now.UnixNano())
		s.mu.RUnlock()
		return b, now
	}
	s.mu.RUnlock()

	s.mu.Lock()
	b = s.buckets[key]
	now = time.Now()
	if b == nil {
		b = &bucket{
			tokens: newTokenBucket(float64(l.burst), l.rate, now),
			ttl:    l.ttl,
		}
		s.keys = append(s.keys, key)
		s.buckets[key] = b
	}
	b.lastSeen.Store(now.UnixNano())
	s.mu.Unlock()
	return b, now
}

// Concurrent readers may finish out of order. Keep the most recent timestamp.
func (b *bucket) touch(now int64) {
	for seen := b.lastSeen.Load(); seen < now; seen = b.lastSeen.Load() {
		if b.lastSeen.CompareAndSwap(seen, now) {
			return
		}
	}
}

// shard is a shard of the bucket map.
type shard struct {
	mu      sync.RWMutex
	buckets map[bucketKey]*bucket
	keys    []bucketKey // Live keys used by cursor-based eviction.
	cursor  int         // Next key index to scan.
	large   bool        // Reached the release threshold since the last map replacement.
	sparse  bool        // A large shard had at most one live batch at the previous sweep.
}

// trim runs under the shard lock once per sweep. Wait for two low-occupancy
// observations before copying live keys. Walking keys avoids scanning the
// high-water capacity of the map. Preserve order, cursor and bucket identity.
func (s *shard) trim(compactions *int) {
	n := len(s.keys)
	if n >= releaseThreshold {
		s.large = true
	}
	if !s.large {
		return
	}
	switch {
	case n == 0:
		s.buckets = make(map[bucketKey]*bucket)
	case n > evictScanBatchSize:
		s.sparse = false
		return
	case !s.sparse || *compactions == 0:
		s.sparse = true
		return
	default:
		buckets := make(map[bucketKey]*bucket, n)
		for _, key := range s.keys {
			buckets[key] = s.buckets[key]
		}
		s.buckets = buckets
		s.keys = append([]bucketKey(nil), s.keys...)
		*compactions--
	}
	s.large = false
	s.sparse = false
}

// bucket holds the state of one rate limiting key.
type bucket struct {
	tokens   tokenBucket
	ttl      time.Duration
	lastSeen atomic.Int64 // Unix nanoseconds of the last access
}

// bucketKey identifies a bucket by scene and dimension.
//
// Using the structured key avoids building a concatenated key on every Allow call.
type bucketKey struct {
	scene     uint32
	dimension string
}

// Keep long dimensions in the same shard for the lifetime of the process.
var dimensionSeed = maphash.MakeSeed()

// shortShardIndex keeps the original FNV-1a mapping for short dimensions.
func shortShardIndex(key bucketKey) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)

	hash := uint32(offset32)
	hash ^= key.scene
	hash *= prime32

	for i := range len(key.dimension) {
		hash ^= uint32(key.dimension[i])
		hash *= prime32
	}

	return hash % shardCount
}
