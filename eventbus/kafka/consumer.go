package kafka

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/IBM/sarama"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/dobyte/due/v2/log"
)

type consumer struct {
	eb          *Eventbus
	ctx         context.Context
	cancel      context.CancelFunc
	channel     string
	topic       string
	mode        driver.Mode
	pending     []*subscription // waiting for activation, guarded by eb.mu
	ready       chan struct{}
	done        chan struct{}
	started     bool
	session     context.Context // guarded by eb.mu along with ready, started and startErr
	startErr    error
	unavailable map[int32]struct{} // missing broadcast partitions, guarded by eb.mu
	claims      atomic.Int32
	assigned    chan struct{}   // replaced in Setup after the previous session has drained
	subs        []*subscription // guarded by eb.mu
	snapshot    []*subscription // Immutable broadcast view, guarded by eb.mu.
	idx         uint64
}

func newConsumer(b *Eventbus, topic string, mode driver.Mode) *consumer {
	ctx, cancel := context.WithCancel(b.life.Context())
	return &consumer{
		eb: b, ctx: ctx, cancel: cancel,
		channel: b.doMakeChannel(topic), topic: topic, mode: mode,
		ready: make(chan struct{}), done: make(chan struct{}),
	}
}

func (c *consumer) signal(err error) {
	c.eb.mu.Lock()
	defer c.eb.mu.Unlock()
	c.startErr = err
	c.started = err == nil
	if err != nil {
		close(c.ready)
		return
	}
	if c.session == nil || c.session.Err() == nil {
		c.activateLocked()
	}
}

// Keep an open channel across incomplete assignments so existing waiters
// can still observe the next successful session.
func (c *consumer) resetReadyLocked() {
	select {
	case <-c.ready:
		c.ready = make(chan struct{})
	default:
	}
}

// Activate before the first dispatch, while holding eb.mu. A timeout
// after this point cannot turn an already delivered subscription into an error.
func (c *consumer) activateLocked() {
	for _, sub := range c.pending {
		if sub.wait.Err() == nil && c.ctx.Err() == nil {
			sub.wait = nil
			c.subs = append(c.subs, sub)
			c.snapshot = nil
		}
	}
	c.pending = nil
	close(c.ready)
}

// Caller holds eb.mu. Pending subscriptions keep the reader alive but
// cannot receive messages from other partitions or reclaimed entries.
func (c *consumer) subscribeLocked(ctx context.Context, sub *subscription) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.startErr != nil {
		return c.startErr
	}
	if c.ctx.Err() != nil {
		return errors.ErrIllegalOperation
	}
	if c.session != nil && c.session.Err() != nil {
		c.resetReadyLocked()
	}
	ready := c.ready
	select {
	case <-ready:
		c.subs = append(c.subs, sub)
		c.snapshot = nil
		return nil
	default:
	}
	sub.wait = ctx
	c.pending = append(c.pending, sub)
	c.eb.mu.Unlock()
	select {
	case <-ready:
	case <-ctx.Done():
	case <-c.ctx.Done():
	}
	c.eb.mu.Lock()
	if sub.wait == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.startErr != nil {
		return c.startErr
	}
	return errors.ErrIllegalOperation
}

func (c *consumer) run(groupID string) {
	defer func() {
		c.cancel()
		c.eb.mu.Lock()
		delete(c.eb.consumers, c.channel)
		close(c.done)
		c.eb.mu.Unlock()
	}()
	if err := c.eb.createTopic(c.ctx, c.channel); err != nil {
		c.signal(err)
		return
	}
	if c.mode != driver.Broadcast {
		c.runGroup(groupID)
	} else {
		c.runBroadcast()
	}
}

// Keep a single subscription below Sarama's default of five in-flight requests per broker.
const partitionOpenLimit = 4

type partitionStart struct {
	reader sarama.PartitionConsumer
	offset int64
}

// Freeze the high watermark across disconnects before the first message.
func (c *consumer) openPartition(p int32) (partitionStart, error) {
	offset, err := c.eb.client.GetOffset(c.channel, p, sarama.OffsetNewest)
	if err != nil {
		return partitionStart{}, err
	}
	if offset < 0 {
		return partitionStart{}, sarama.ErrOffsetOutOfRange
	}
	if err := c.ctx.Err(); err != nil {
		return partitionStart{}, err
	}
	reader, err := c.eb.consumer.ConsumePartition(c.channel, p, offset)
	return partitionStart{reader: reader, offset: offset}, err
}

// Each worker owns one result slot at a time. Stop assigning work on the
// first fatal failure and join in-flight opens before returning.
func (c *consumer) parallelOpen(count, limit int, open func(int) error) error {
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
		next     int
		worker   = func() {
			for c.ctx.Err() == nil {
				mu.Lock()
				if next == count || firstErr != nil {
					mu.Unlock()
					return
				}
				i := next
				next++
				mu.Unlock()
				if err := open(i); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}
			}
		}
	)
	for range min(limit, count) - 1 {
		wg.Go(worker)
	}
	worker()
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return c.ctx.Err()
}

func (c *consumer) openPartitions(partitions []int32, limit int) ([]partitionStart, error) {
	starts := make([]partitionStart, len(partitions))
	if err := c.parallelOpen(len(partitions), limit, func(i int) error {
		start, err := c.openPartition(partitions[i])
		starts[i] = start
		return err
	}); err != nil {
		for _, start := range starts {
			if start.reader != nil {
				_ = start.reader.Close()
			}
		}
		return nil, err
	}
	return starts, nil
}

func (c *consumer) runBroadcast() {
	partitions, err := c.eb.consumer.Partitions(c.channel)
	if err != nil {
		c.signal(err)
		return
	}
	if len(partitions) == 0 {
		c.signal(errors.ErrInvalidArgument)
		return
	}
	starts, err := c.openPartitions(partitions, partitionOpenLimit)
	if err != nil {
		c.signal(err)
		return
	}
	var (
		wg      sync.WaitGroup
		ticker  *time.Ticker
		readers = make(map[int32]sarama.PartitionConsumer, len(partitions))
	)
	c.signal(nil)
	for i, p := range partitions {
		start := starts[i]
		readers[p] = start.reader
		wg.Go(func() { c.watchPartition(p, start.reader, start.offset) })
	}
	defer wg.Wait()
	ticker = time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.refreshPartitions(readers, &wg)
		}
	}
}

// New partitions start at the oldest retained offset to cover the interval
// between expansion and metadata refresh. Existing readers are never restarted.
func (c *consumer) refreshPartitions(readers map[int32]sarama.PartitionConsumer, wg *sync.WaitGroup) {
	if err := c.eb.client.RefreshMetadata(c.channel); err != nil {
		log.Warnf("refresh Kafka metadata for %s: %v", c.channel, err)
		return
	}
	partitions, err := c.eb.consumer.Partitions(c.channel)
	if err != nil {
		log.Warnf("list Kafka partitions for %s: %v", c.channel, err)
		return
	}
	// Mark the entire expansion unavailable before any worker can signal
	// readiness. A failed open stays unavailable until the next refresh.
	var (
		missing []int32
		opened  []sarama.PartitionConsumer
	)
	for _, p := range partitions {
		if _, ok := readers[p]; !ok {
			c.partitionState(p, false)
			readers[p] = nil // Reserve the partition only once in this refresh.
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		return
	}
	opened = make([]sarama.PartitionConsumer, len(missing))
	_ = c.parallelOpen(len(missing), partitionOpenLimit, func(i int) error {
		var (
			p       = missing[i]
			pc, err = c.eb.consumer.ConsumePartition(c.channel, p, sarama.OffsetOldest)
		)
		if err != nil {
			log.Warnf("open Kafka partition %s/%d: %v", c.channel, p, err)
			return nil
		}
		opened[i] = pc
		c.partitionState(p, true)
		wg.Go(func() { c.watchPartition(p, pc, sarama.OffsetOldest) })
		return nil
	})
	for i, p := range missing {
		if opened[i] == nil {
			delete(readers, p)
		} else {
			readers[p] = opened[i]
		}
	}
}

// All known broadcast partitions must have readers before new subscribers
// can rely on the readiness signal. A single reopened reader is insufficient.
func (c *consumer) partitionState(p int32, available bool) {
	c.eb.mu.Lock()
	defer c.eb.mu.Unlock()
	if !available {
		if c.unavailable == nil {
			c.unavailable = make(map[int32]struct{})
		}
		c.unavailable[p] = struct{}{}
		c.resetReadyLocked()
		return
	}
	if _, missing := c.unavailable[p]; missing {
		delete(c.unavailable, p)
		if len(c.unavailable) == 0 && c.started {
			c.activateLocked()
		}
	}
}

// Retention may advance the beginning of the log. Truncation may move its
// end backwards. Use concrete offsets to keep events arriving during backoff.
func (c *consumer) recoverOffset(p int32, next int64) (int64, error) {
	first, err := c.eb.client.GetOffset(c.channel, p, sarama.OffsetOldest)
	if err != nil {
		return next, err
	}
	if next < first {
		return first, nil
	}
	end, err := c.eb.client.GetOffset(c.channel, p, sarama.OffsetNewest)
	if err != nil {
		return next, err
	}
	return min(next, end), nil
}

// A closed error channel can race buffered messages. Drain Messages until
// its own EOF and keep the next offset for this partition across retries.
func (c *consumer) watchPartition(p int32, pc sarama.PartitionConsumer, next int64) {
	var (
		worker driver.DeliveryWorker
		errs   <-chan *sarama.ConsumerError
		delay  = 100 * time.Millisecond
	)
	defer worker.Close()
	if pc != nil {
		errs = pc.Errors()
	}
	for c.ctx.Err() == nil {
		if pc == nil {
			if !driver.Wait(c.ctx, delay) {
				return
			}
			reader, err := c.eb.consumer.ConsumePartition(c.channel, p, next)
			if err != nil {
				log.Errorf("open Kafka partition %s/%d: %v", c.channel, p, err)
				if next >= 0 && errors.Is(err, sarama.ErrOffsetOutOfRange) {
					next, err = c.recoverOffset(p, next)
					if err != nil {
						log.Warnf("resolve Kafka offsets for %s/%d: %v", c.channel, p, err)
					}
				}
				delay = min(2*delay, 10*time.Second)
				continue
			}
			pc = reader
			errs = pc.Errors()
			c.partitionState(p, true)
			delay = 100 * time.Millisecond
		}
		select {
		case <-c.ctx.Done():
			continue
		case msg, ok := <-pc.Messages():
			if !ok {
				c.partitionState(p, false)
				_ = pc.Close()
				pc = nil
				continue
			}
			next = msg.Offset + 1
			c.dispatch(c.ctx, msg.Value, &worker)
		case err, ok := <-errs:
			if !ok {
				c.partitionState(p, false)
				errs = nil
				continue
			}
			log.Errorf("Kafka partition %s/%d: %v", c.channel, p, err)
		}
	}
	if pc != nil {
		_ = pc.Close()
	}
}

// A new reliable group needs a replayable starting point even if it crashes
// before its first commit. Never mutate the shared client's configuration.
type configuredClient struct {
	sarama.Client
	cfg sarama.Config
}

func (g *configuredClient) Config() *sarama.Config { return &g.cfg }

func (c *consumer) groupClient() sarama.Client {
	if c.mode != driver.Reliable {
		return c.eb.client
	}
	cfg := *c.eb.client.Config()
	cfg.Consumer.Offsets.Initial = sarama.OffsetOldest
	cfg.Consumer.Offsets.AutoCommit.Enable = true
	if cfg.Consumer.Offsets.AutoCommit.Interval <= 0 {
		cfg.Consumer.Offsets.AutoCommit.Interval = time.Second
	}
	return &configuredClient{Client: c.eb.client, cfg: cfg}
}

func (c *consumer) runGroup(groupID string) {
	group, err := sarama.NewConsumerGroupFromClient(groupID, c.groupClient())
	if err != nil {
		c.signal(err)
		return
	}
	var (
		wg    sync.WaitGroup
		delay = 100 * time.Millisecond
	)
	wg.Go(func() {
		for err := range group.Errors() {
			log.Errorf("Kafka group %s: %v", groupID, err)
		}
	})
	defer func() {
		_ = group.Close()
		wg.Wait()
	}()
	for c.ctx.Err() == nil {
		err = group.Consume(c.ctx, []string{c.channel}, c)
		if err == nil {
			delay = 100 * time.Millisecond
			continue
		}
		c.eb.mu.Lock()
		started := c.started
		c.eb.mu.Unlock()
		if !started {
			c.signal(err)
			return
		}
		if errors.Is(err, sarama.ErrClosedConsumerGroup) {
			return
		}
		log.Errorf("Kafka group %s: %v", groupID, err)
		if !driver.Wait(c.ctx, delay) {
			return
		}
		delay = min(2*delay, 10*time.Second)
	}
}

func (c *consumer) Setup(s sarama.ConsumerGroupSession) error {
	c.eb.mu.Lock()
	c.resetReadyLocked()
	c.session = s.Context()
	c.eb.mu.Unlock()
	n := len(s.Claims()[c.channel])
	c.assigned = make(chan struct{})
	c.claims.Store(int32(n))
	if n == 0 {
		close(c.assigned)
		c.signal(nil)
	}
	return nil
}

func (c *consumer) Cleanup(sarama.ConsumerGroupSession) error {
	c.eb.mu.Lock()
	c.resetReadyLocked()
	c.session = nil
	c.eb.mu.Unlock()
	return nil
}

func (c *consumer) ConsumeClaim(session sarama.ConsumerGroupSession, claim sarama.ConsumerGroupClaim) error {
	var (
		worker driver.DeliveryWorker
		ctx    = session.Context()
	)
	defer worker.Close()
	if c.claims.Add(-1) == 0 {
		if ctx.Err() != nil || c.ctx.Err() != nil {
			return nil
		}
		c.signal(nil)
		close(c.assigned)
	}
	select {
	case <-ctx.Done():
		return nil
	case <-c.ctx.Done():
		return nil
	case <-c.assigned:
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case msg, ok := <-claim.Messages():
			if !ok {
				return nil
			}
			if !c.dispatch(ctx, msg.Value, &worker) || ctx.Err() != nil {
				return nil
			}
			session.MarkMessage(msg, "")
		}
	}
}

// subscriptions returns either an immutable broadcast snapshot or the
// next group member. Both are selected under the activation lock.
func (c *consumer) subscriptions() ([]*subscription, *subscription) {
	c.eb.mu.Lock()
	defer c.eb.mu.Unlock()
	if len(c.subs) == 0 {
		return nil, nil
	}
	if c.mode != driver.Broadcast {
		sub := c.subs[c.idx%uint64(len(c.subs))]
		c.idx++
		return nil, sub
	}
	if c.snapshot == nil {
		c.snapshot = slices.Clone(c.subs)
	}
	return c.snapshot, nil
}

func (c *consumer) dispatch(ctx context.Context, raw []byte, worker *driver.DeliveryWorker) bool {
	event, err := driver.Decode(raw)
	if err == nil && event.Topic != c.topic {
		err = errors.ErrInvalidMessage
	}
	if err != nil {
		log.Errorf("invalid Kafka event on %s: %v", c.channel, err)
		return c.mode != driver.Broadcast && c.deadLetter(ctx, raw)
	}
	if ttl := c.eb.opts.staleDuration; ttl > 0 && time.Since(event.Timestamp) > ttl {
		// After a rebalance we cannot distinguish a first delivery from
		// a failed DLQ write. Preserve the original bytes in reliable mode.
		if c.mode == driver.Reliable {
			return c.deadLetter(ctx, raw)
		}
		return true
	}
	subs, sub := c.subscriptions()
	if c.mode == driver.Broadcast {
		for _, member := range subs {
			_ = worker.Deliver(member.ctx, member.handler, event, 1)
		}
		return len(subs) > 0 && ctx.Err() == nil
	}
	if sub == nil {
		return false
	}
	// Rebalance and unsubscribe independently end a delivery.
	delivery, cancel := context.WithCancel(sub.ctx)
	stop := context.AfterFunc(ctx, cancel)
	if ctx.Err() == nil && sub.ctx.Err() == nil {
		err = worker.Deliver(delivery, sub.handler, event, 3)
	}
	stop()
	cancel()
	if ctx.Err() != nil || sub.ctx.Err() != nil {
		return false
	}
	if err != nil {
		log.Errorf("Kafka event %s/%s failed: %v", event.Topic, event.ID, err)
		return c.deadLetter(ctx, raw)
	}
	return ctx.Err() == nil
}

// Keep ordinary topics ending in ".dead" independent of the dead letter stream.
func deadTopic(channel string) string {
	const prefix = "due-dlq."
	if len(prefix)+len(channel) > 249 {
		return fmt.Sprintf("%s%x", prefix, sha256.Sum256([]byte(channel)))
	}
	return prefix + channel
}

// A failed DLQ write must not be skipped by committing a later partition offset.
func (c *consumer) deadLetter(ctx context.Context, raw []byte) bool {
	producer := c.eb.producer
	if c.eb.client.Config().Producer.RequiredAcks == sarama.NoResponse {
		producer = c.eb.deadProducer
		if producer == nil {
			return false
		}
	}
	var (
		channel = deadTopic(c.channel)
		delay   = time.Second
	)
	for ctx.Err() == nil {
		err := c.eb.send(ctx, producer, channel, raw)
		if err == nil {
			return true
		}
		log.Errorf("write Kafka dead letter %s: %v", channel, err)
		if !driver.Wait(ctx, delay) {
			break
		}
		delay = min(2*delay, 30*time.Second)
	}
	return false
}
