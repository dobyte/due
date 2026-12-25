package kafka

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/IBM/sarama"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/eventbus/driver"
)

type clientStub struct {
	sarama.Client
	cfg    *sarama.Config
	closes int
}

func (s *clientStub) Controller() (*sarama.Broker, error) {
	return sarama.NewBroker("127.0.0.1:1"), nil
}
func (s *clientStub) Topics() ([]string, error)                     { return nil, nil }
func (s *clientStub) GetOffset(string, int32, int64) (int64, error) { return 0, nil }
func (s *clientStub) Closed() bool                                  { return s.closes > 0 }
func (s *clientStub) Close() error                                  { s.closes++; return nil }
func (s *clientStub) Config() *sarama.Config                        { return s.cfg }

func TestOwnership(t *testing.T) {
	var (
		b    *Eventbus
		stub = &clientStub{cfg: sarama.NewConfig()}
	)
	stub.cfg.Producer.Return.Successes = true
	b = NewEventbus(WithClient(stub))
	if err := b.openAdmin(t.Context()); err != nil || b.clusterAdmin == nil {
		t.Fatal("admin unavailable")
	}
	if err := b.Close(); err != nil || stub.closes != 0 {
		t.Fatal(stub.closes, err)
	}
}

func TestRecoveryAfterFailedDial(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var (
		b      *Eventbus
		broker *sarama.MockBroker
		addr   = listener.Addr().String()
	)
	_ = listener.Close()
	b = NewEventbus(WithAddrs(addr), WithVersion("2.8.0"))
	defer b.Close()
	if err = b.Publish(t.Context(), "a", 1); err == nil {
		t.Fatal("unavailable broker")
	}
	broker = sarama.NewMockBrokerAddr(t, 1, addr)
	defer broker.Close()
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
		"MetadataRequest":    sarama.NewMockMetadataResponse(t).SetBroker(addr, 1).SetController(1),
	})
	time.Sleep(1100 * time.Millisecond)
	if err = b.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = b.openAdmin(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = b.Close(); err != nil {
		t.Fatal("client closed twice", err)
	}
}

type adminStub struct {
	sarama.ClusterAdmin
	calls    int
	validate bool
	topic    string
}

func (a *adminStub) CreateTopic(topic string, _ *sarama.TopicDetail, check bool) error {
	a.calls++
	a.validate = check
	a.topic = topic
	return nil
}
func (a *adminStub) Close() error { return nil }

type producerStub struct {
	sarama.SyncProducer
	start    chan struct{}
	resume   chan struct{}
	closed   atomic.Bool
	messages []*sarama.ProducerMessage
	fail     bool
}

func (p *producerStub) SendMessage(m *sarama.ProducerMessage) (int32, int64, error) {
	if p.start != nil {
		close(p.start)
		<-p.resume
	}
	if p.closed.Load() {
		panic("send after close")
	}
	p.messages = append(p.messages, m)
	if p.fail {
		return 0, 0, errors.ErrUnknownError
	}
	return 0, 0, nil
}
func (p *producerStub) Close() error { p.closed.Store(true); return nil }

type readerStub struct {
	sarama.Consumer
	start  chan struct{}
	resume chan struct{}
	pc     *partitionStub
}

func (s *readerStub) Partitions(string) ([]int32, error) { return []int32{0}, nil }
func (s *readerStub) ConsumePartition(string, int32, int64) (sarama.PartitionConsumer, error) {
	close(s.start)
	<-s.resume
	return s.pc, nil
}
func (s *readerStub) Close() error { return nil }

type partitionStub struct {
	sarama.PartitionConsumer
	messages chan *sarama.ConsumerMessage
}

func (s *partitionStub) Messages() <-chan *sarama.ConsumerMessage { return s.messages }
func (s *partitionStub) Errors() <-chan *sarama.ConsumerError     { return nil }
func (s *partitionStub) Close() error                             { return nil }

func testBus(t *testing.T) *Eventbus {
	t.Helper()
	b := &Eventbus{life: driver.NewLifetime(t.Context()), opts: defaultOptions(), consumers: make(map[string]*consumer), client: &clientStub{cfg: sarama.NewConfig()}, consumer: &readerStub{}, producer: &producerStub{}}
	if err := b.connector.Open(t.Context(), b.life.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	b.opts.prefix = ""
	b.opts.autoCreateTopic = false
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func TestCloseWaitsForPublish(t *testing.T) {
	var (
		b        = testBus(t)
		producer = &producerStub{start: make(chan struct{}), resume: make(chan struct{})}
		publish  = make(chan error, 1)
		closed   = make(chan error, 1)
	)
	b.producer = producer
	go func() { publish <- b.Publish(t.Context(), "a", 1) }()
	<-producer.start
	go func() { closed <- b.Close() }()
	<-b.life.Context().Done()
	if producer.closed.Load() {
		t.Error("producer closed during publish")
	}
	close(producer.resume)
	if err := <-publish; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if err := b.Publish(t.Context(), "a", 2); err == nil {
		t.Fatal("publish after close")
	}
}

func TestReadyAndReentrantClose(t *testing.T) {
	for _, closeBus := range []bool{false, true} {
		var (
			sub    eventbus.Subscription
			b      = testBus(t)
			admin  = &adminStub{}
			reader = &readerStub{start: make(chan struct{}), resume: make(chan struct{}), pc: &partitionStub{messages: make(chan *sarama.ConsumerMessage, 1)}}
			resume = sync.OnceFunc(func() { close(reader.resume) })
			ready  = make(chan error, 1)
			done   = make(chan error, 1)
		)
		defer resume()
		b.consumer = reader
		b.opts.autoCreateTopic = true
		b.clusterAdmin = admin
		_ = b.adminConnector.Open(t.Context(), b.life.Context(), func() error { return nil })
		go func() {
			var err error
			sub, err = b.Subscribe(t.Context(), "a", func(*eventbus.Event) {
				if closeBus {
					done <- b.Close()
				} else {
					done <- sub.Unsubscribe(t.Context())
				}
			})
			ready <- err
		}()
		<-reader.start
		select {
		case err := <-ready:
			t.Fatal("subscription returned before partition opened", err)
		case <-time.After(30 * time.Millisecond):
		}
		if admin.validate || admin.topic != b.doMakeChannel("a") {
			t.Fatal("topic not created")
		}
		resume()
		if err := <-ready; err != nil {
			t.Fatal(err)
		}
		raw, err := driver.Encode("a", "id", 1, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		reader.pc.messages <- &sarama.ConsumerMessage{Value: raw}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("callback waited for itself")
		}
	}
}

type mockSession struct {
	sarama.ConsumerGroupSession
	ctx    context.Context
	marked int
}

func (s *mockSession) MarkMessage(*sarama.ConsumerMessage, string) { s.marked++ }
func (s *mockSession) Context() context.Context                    { return s.ctx }
func (s *mockSession) Claims() map[string][]int32                  { return map[string][]int32{"a": {0}} }

type mockClaim struct {
	sarama.ConsumerGroupClaim
	ch chan *sarama.ConsumerMessage
}

func (c *mockClaim) Messages() <-chan *sarama.ConsumerMessage { return c.ch }

func TestGroupCommitOnlyAfterSuccessOrDeadLetter(t *testing.T) {
	var (
		calls    int
		b        = testBus(t)
		c        = newConsumer(b, "a", driver.Reliable)
		producer = b.producer.(*producerStub)
		session  = &mockSession{ctx: c.ctx}
		claim    = &mockClaim{ch: make(chan *sarama.ConsumerMessage, 3)}
	)
	defer c.cancel()
	c.subs = []*subscription{{consumer: c, ctx: c.ctx, handler: func(ctx context.Context, e *eventbus.Event) error {
		calls++
		if e.ID == "ok" && calls == 2 {
			return nil
		}
		if calls == 1 {
			panic("transient")
		}
		return errors.ErrUnknownError
	}}}
	for _, id := range []string{"ok", "failed"} {
		raw, err := driver.Encode("a", id, 123, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		claim.ch <- &sarama.ConsumerMessage{Value: raw}
	}
	claim.ch <- &sarama.ConsumerMessage{Value: []byte("invalid")}
	close(claim.ch)
	_ = c.Setup(session)
	if err := c.ConsumeClaim(session, claim); err != nil {
		t.Fatal(err)
	}
	if session.marked != 3 || calls != 5 || len(producer.messages) != 2 || producer.messages[0].Topic != "due-dlq.a" {
		t.Fatal(session.marked, calls, producer.messages)
	}
}

func TestDeadLetterFailureDoesNotMark(t *testing.T) {
	var (
		b        = testBus(t)
		c        = newConsumer(b, "a", driver.Reliable)
		producer = &producerStub{fail: true, start: make(chan struct{}), resume: make(chan struct{})}
		session  = &mockSession{ctx: c.ctx}
		claim    = &mockClaim{ch: make(chan *sarama.ConsumerMessage, 1)}
		done     = make(chan error, 1)
	)
	b.producer = producer
	claim.ch <- &sarama.ConsumerMessage{Value: []byte("invalid")}
	close(claim.ch)
	_ = c.Setup(session)
	go func() { done <- c.ConsumeClaim(session, claim) }()
	<-producer.start
	c.cancel()
	close(producer.resume)
	if err := <-done; err != nil || session.marked != 0 {
		t.Fatal(err, session.marked)
	}
}

func TestReliableInitialOffsetDoesNotChangeLegacyClient(t *testing.T) {
	var (
		b   = testBus(t)
		cfg = sarama.NewConfig()
		c   = newConsumer(b, "a", driver.Reliable)
	)
	defer c.cancel()
	cfg.Consumer.Offsets.Initial = sarama.OffsetNewest
	cfg.Consumer.Offsets.AutoCommit.Enable = false
	b.client = &clientStub{cfg: cfg}
	if offsets := c.groupClient().Config().Consumer.Offsets; offsets.Initial != sarama.OffsetOldest || !offsets.AutoCommit.Enable {
		t.Fatal("reliable group may skip its first uncommitted event")
	}
	c.mode = driver.Balanced
	if c.groupClient() != b.client || cfg.Consumer.Offsets.Initial != sarama.OffsetNewest || cfg.Consumer.Offsets.AutoCommit.Enable {
		t.Fatal("legacy offset configuration changed")
	}
}

type multiSession struct {
	*mockSession
	marks atomic.Int32
}

func (s *multiSession) Claims() map[string][]int32                  { return map[string][]int32{"a": {0, 1}} }
func (s *multiSession) MarkMessage(*sarama.ConsumerMessage, string) { s.marks.Add(1) }

func TestSessionBarrierResetsAndCancels(t *testing.T) {
	var (
		calls atomic.Int32
		c     = newConsumer(testBus(t), "a", driver.Reliable)
	)
	defer c.cancel()
	c.subs = []*subscription{newSubscription(c, func(context.Context, *eventbus.Event) error {
		calls.Add(1)
		return nil
	})}
	raw, err := driver.Encode("a", "id", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, complete := range []bool{true, false} {
		ctx, cancel := context.WithCancel(c.ctx)
		var (
			s      = &multiSession{mockSession: &mockSession{ctx: ctx}}
			first  = &mockClaim{ch: make(chan *sarama.ConsumerMessage, 1)}
			second = &mockClaim{ch: make(chan *sarama.ConsumerMessage)}
			done   = make(chan error, 1)
			before = calls.Load()
		)
		first.ch <- &sarama.ConsumerMessage{Value: raw}
		close(first.ch)
		close(second.ch)
		if err := c.Setup(s); err != nil {
			cancel()
			t.Fatal(err)
		}
		go func() { done <- c.ConsumeClaim(s, first) }()
		select {
		case <-done:
			cancel()
			t.Fatal("partial assignment consumed a message")
		case <-time.After(50 * time.Millisecond):
		}
		if complete {
			if err := c.ConsumeClaim(s, second); err != nil {
				cancel()
				t.Fatal(err)
			}
		} else {
			cancel()
		}
		select {
		case err := <-done:
			if err != nil {
				cancel()
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			cancel()
			t.Fatal("claim remained blocked")
		}
		cancel()
		if (s.marks.Load() == 1) != complete || (calls.Load() == before+1) != complete {
			t.Fatal(complete, s.marks.Load(), calls.Load())
		}
	}
}

func TestRemovedHandlerDoesNotRetryOrCommit(t *testing.T) {
	var (
		calls atomic.Int32
		sub   *subscription
		b     = testBus(t)
		c     = newConsumer(b, "a", driver.Reliable)
	)
	defer c.cancel()
	sub = newSubscription(c, func(ctx context.Context, _ *eventbus.Event) error {
		calls.Add(1)
		_ = sub.Unsubscribe(ctx)
		return errors.ErrUnknownError
	})
	c.subs = []*subscription{sub, newSubscription(c, func(context.Context, *eventbus.Event) error { return nil })}
	raw, err := driver.Encode("a", "id", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if dispatchOnce(c, c.ctx, raw) {
		t.Fatal("marked canceled delivery")
	}
	if calls.Load() != 1 || len(b.producer.(*producerStub).messages) != 0 {
		t.Fatal(calls.Load())
	}
	if !dispatchOnce(c, c.ctx, raw) {
		t.Fatal("remaining handler did not receive redelivery")
	}
}

func TestNoResponseRejectedForReliableConsumer(t *testing.T) {
	b := testBus(t)
	b.client.Config().Producer.RequiredAcks = sarama.NoResponse
	_, err := b.SubscribeReliable(t.Context(), "a", func(context.Context, *eventbus.Event) error { return nil })
	if !errors.Is(err, errors.ErrInvalidArgument) {
		t.Fatal(err)
	}
	c := newConsumer(b, "a", driver.Balanced)
	defer c.cancel()
	if c.deadLetter(c.ctx, []byte("bad")) {
		t.Fatal("unconfirmed dead letter accepted")
	}
}

func TestDeadTopicIsolation(t *testing.T) {
	var (
		called atomic.Bool
		b      = testBus(t)
		c      = newConsumer(b, "a.dead", driver.Reliable)
	)
	defer c.cancel()
	c.subs = []*subscription{newSubscription(c, func(context.Context, *eventbus.Event) error { called.Store(true); return nil })}
	if deadTopic("a") == c.channel {
		t.Fatal("dead topic collides with business topic")
	}
	raw, err := driver.Encode("a", "id", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !dispatchOnce(c, c.ctx, raw) || called.Load() {
		t.Fatal("mismatched topic reached business handler")
	}
	if len(b.producer.(*producerStub).messages) != 1 {
		t.Fatal("mismatched message not quarantined")
	}
}

type refreshClient struct{ *clientStub }

func (r *refreshClient) RefreshMetadata(...string) error { return nil }

type expandedReader struct {
	*readerStub
	opens  int
	offset int64
}

func (r *expandedReader) Partitions(string) ([]int32, error) { return []int32{0, 1}, nil }
func (r *expandedReader) ConsumePartition(_ string, _ int32, offset int64) (sarama.PartitionConsumer, error) {
	r.opens++
	r.offset = offset
	return r.pc, nil
}

func TestRefreshAddsNewPartitionOnce(t *testing.T) {
	var (
		wg      sync.WaitGroup
		b       = testBus(t)
		c       = newConsumer(b, "a", driver.Broadcast)
		r       = &expandedReader{readerStub: &readerStub{pc: &partitionStub{messages: make(chan *sarama.ConsumerMessage, 1)}}}
		readers = map[int32]sarama.PartitionConsumer{0: &partitionStub{}}
		got     = make(chan string, 1)
	)
	defer func() { c.cancel(); wg.Wait() }()
	b.client = &refreshClient{b.client.(*clientStub)}
	b.consumer = r
	c.subs = []*subscription{newSubscription(c, func(_ context.Context, e *eventbus.Event) error { got <- e.ID; return nil })}
	c.refreshPartitions(readers, &wg)
	c.refreshPartitions(readers, &wg)
	if r.opens != 1 || r.offset != sarama.OffsetOldest {
		t.Fatal(r.opens, r.offset)
	}
	raw, err := driver.Encode("a", "new-partition", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r.pc.messages <- &sarama.ConsumerMessage{Value: raw}
	select {
	case id := <-got:
		if id != "new-partition" {
			t.Fatal(id)
		}
	case <-time.After(time.Second):
		t.Fatal("new partition not consumed")
	}
}

func TestExpiredReliableRedeliveryAfterFailedDeadLetter(t *testing.T) {
	var (
		calls int
		b     = testBus(t)
		c     = newConsumer(b, "a", driver.Reliable)
		p     = &producerStub{fail: true, start: make(chan struct{}), resume: make(chan struct{})}
		done  = make(chan error, 1)
	)
	defer c.cancel()
	b.producer = p
	c.subs = []*subscription{newSubscription(c, func(context.Context, *eventbus.Event) error { calls++; return errors.ErrUnknownError })}
	raw, err := driver.Encode("a", "failed", 123, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *mockClaim {
		cl := &mockClaim{ch: make(chan *sarama.ConsumerMessage, 1)}
		cl.ch <- &sarama.ConsumerMessage{Value: raw}
		close(cl.ch)
		return cl
	}
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	first := &mockSession{ctx: ctx}
	_ = c.Setup(first)
	go func() { done <- c.ConsumeClaim(first, claim()) }()
	<-p.start
	cancel()
	close(p.resume)
	if err = <-done; err != nil || first.marked != 0 {
		t.Fatal(first.marked, err)
	}
	_ = c.Cleanup(first)
	b.opts.staleDuration = time.Millisecond
	p.fail = false
	p.start = nil
	second := &mockSession{ctx: c.ctx}
	_ = c.Setup(second)
	if err = c.ConsumeClaim(second, claim()); err != nil {
		t.Fatal(err)
	}
	if second.marked != 1 || calls != 3 || len(p.messages) != 2 || p.messages[1].Topic != deadTopic("a") {
		t.Fatal(second.marked, calls, p.messages)
	}
	data, err := p.messages[1].Value.Encode()
	if err != nil || string(data) != string(raw) {
		t.Fatal("dead letter lost original event", err)
	}
	c.mode = driver.Balanced
	if !dispatchOnce(c, c.ctx, raw) || len(p.messages) != 2 {
		t.Fatal("legacy expiry changed")
	}
}

func TestSubscribeWaitsForCurrentAssignment(t *testing.T) {
	var (
		b     = testBus(t)
		c     = newConsumer(b, "a", driver.Reliable)
		fn    = func(context.Context, *eventbus.Event) error { return nil }
		claim = &mockClaim{ch: make(chan *sarama.ConsumerMessage)}
	)
	defer c.cancel()
	close(claim.ch)
	b.consumers["a"] = c
	c.subs = []*subscription{newSubscription(c, fn)}
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	s := &mockSession{ctx: ctx}
	_ = c.Setup(s)
	_ = c.ConsumeClaim(s, claim)
	if _, err := b.SubscribeReliable(t.Context(), "a", fn); err != nil {
		t.Fatal(err)
	}
	cancel()
	assertWaiting := func() {
		t.Helper()
		wait, stop := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer stop()
		if sub, err := b.SubscribeReliable(wait, "a", fn); sub != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("stale session reported ready", sub, err)
		}
	}
	assertWaiting()
	_ = c.Cleanup(s)
	assertWaiting()
	next := &mockSession{ctx: c.ctx}
	_ = c.Setup(next)
	assertWaiting()
	_ = c.ConsumeClaim(next, claim)
	if _, err := b.SubscribeReliable(t.Context(), "a", fn); err != nil {
		t.Fatal(err)
	}
}

func TestBalancedNoResponseUsesConfirmedDeadProducer(t *testing.T) {
	var (
		broker = sarama.NewMockBroker(t, 1)
		cfg    = sarama.NewConfig()
	)
	defer broker.Close()
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
		"MetadataRequest":    sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), 1).SetController(1).SetLeader(deadTopic("a"), 0, 1),
		"ProduceRequest":     sarama.NewMockProduceResponse(t),
	})
	cfg.Version = sarama.V2_8_0_0
	cfg.Producer.Return.Successes = true
	cfg.Producer.RequiredAcks = sarama.NoResponse
	client, err := sarama.NewClient([]string{broker.Addr()}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var (
		b = NewEventbus(WithClient(client), WithPrefix(""), WithAutoCreateTopic(false))
		c = newConsumer(b, "a", driver.Balanced)
	)
	defer b.Close()
	defer c.cancel()
	b.consumers["a"] = c
	c.signal(nil)
	if _, err = b.Subscribe(t.Context(), "a", func(*eventbus.Event) {}, true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
	defer cancel()
	if !dispatchOnce(c, ctx, []byte("bad")) || client.Config().Producer.RequiredAcks != sarama.NoResponse {
		t.Fatal("failed to isolate DLQ acknowledgements")
	}
	if err = b.Close(); err != nil || client.Closed() {
		t.Fatal("external client ownership", err)
	}
	for _, exchange := range broker.History() {
		if req, ok := exchange.Request.(*sarama.ProduceRequest); ok {
			if req.RequiredAcks != sarama.WaitForAll {
				t.Fatal("unconfirmed dead letter", req.RequiredAcks)
			}
			return
		}
	}
	t.Fatal("missing dead letter request")
}

type closedErrorReader struct {
	*partitionStub
	errs chan *sarama.ConsumerError
}

func (p *closedErrorReader) Errors() <-chan *sarama.ConsumerError { return p.errs }

type recoveringReader struct {
	*readerStub
	offsets chan int64
}

func (r *recoveringReader) ConsumePartition(_ string, _ int32, next int64) (sarama.PartitionConsumer, error) {
	r.offsets <- next
	if next < 150 || next > 200 {
		return nil, sarama.ErrOffsetOutOfRange
	}
	return r.pc, nil
}

type boundsClient struct{ *clientStub }

func (c *boundsClient) GetOffset(_ string, _ int32, which int64) (int64, error) {
	if which == sarama.OffsetOldest {
		return 150, nil
	}
	return 200, nil
}

func TestPartitionRecoveryDrainsAndWaitsForAllReaders(t *testing.T) {
	var (
		b      = testBus(t)
		c      = newConsumer(b, "a", driver.Broadcast)
		pc     = &closedErrorReader{partitionStub: &partitionStub{messages: make(chan *sarama.ConsumerMessage, 10)}, errs: make(chan *sarama.ConsumerError)}
		reader = &recoveringReader{readerStub: &readerStub{pc: &partitionStub{messages: make(chan *sarama.ConsumerMessage)}}, offsets: make(chan int64, 4)}
		done   = make(chan struct{})
		got    = make(chan string, 10)
	)
	b.client = &boundsClient{b.client.(*clientStub)}
	b.consumer = reader
	b.consumers["a"] = c
	c.subs = []*subscription{newSubscription(c, func(_ context.Context, e *eventbus.Event) error { got <- e.ID; return nil })}
	c.signal(nil)
	close(pc.errs)
	go func() { defer close(done); c.watchPartition(0, pc, sarama.OffsetNewest) }()
	defer func() { c.cancel(); <-done }()
	// Make Errors close before the final buffered messages become readable.
	for deadline := time.Now().Add(time.Second); ; {
		b.mu.Lock()
		missing := len(c.unavailable)
		b.mu.Unlock()
		if missing == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("reader stayed ready after EOF")
		}
		time.Sleep(time.Millisecond)
	}
	c.partitionState(1, false)
	raw, err := driver.Encode("a", "tail", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		pc.messages <- &sarama.ConsumerMessage{Offset: int64(90 + i), Value: raw}
	}
	close(pc.messages)
	for _, expected := range []int64{100, 150} {
		select {
		case next := <-reader.offsets:
			if next != expected || len(got) != 10 {
				t.Fatal("lost buffered messages or skipped retained data", next, len(got))
			}
		case <-time.After(2 * time.Second):
			t.Fatal("reader not reopened")
		}
	}
	wait, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	if sub, err := b.Subscribe(wait, "a", func(*eventbus.Event) {}); sub != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("incomplete recovery reported ready", sub, err)
	}
	c.partitionState(1, true)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err = b.Subscribe(ctx, "a", func(*eventbus.Event) {}); err != nil {
		t.Fatal(err)
	}
	if next, err := c.recoverOffset(0, 225); err != nil || next != 200 {
		t.Fatal("wrong offset after truncation", next, err)
	}
	if next, err := c.recoverOffset(0, 175); err != nil || next != 175 {
		t.Fatal("valid offset changed", next, err)
	}
}

func TestBroadcastActivatesOnlyAfterAllPartitionsRecover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			b               = testBus(t)
			c               = newConsumer(b, "a", driver.Broadcast)
			existing, added atomic.Int32
			done            = make(chan error, 1)
		)
		defer c.cancel()
		b.consumers["a"] = c
		c.subs = []*subscription{newSubscription(c, func(context.Context, *eventbus.Event) error { existing.Add(1); return nil })}
		c.signal(nil)
		raw, err := driver.Encode("a", "id", 1, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, recoverReader := range []bool{false, true} {
			c.partitionState(1, false)
			ctx, cancel := context.WithCancel(t.Context())
			go func() { _, err := b.Subscribe(ctx, "a", func(*eventbus.Event) { added.Add(1) }); done <- err }()
			synctest.Wait()
			if len(c.pending) != 1 {
				t.Fatal("new subscriber did not wait")
			}
			dispatchOnce(c, c.ctx, raw)
			if added.Load() != 0 {
				t.Fatal("pending subscriber received broadcast")
			}
			if recoverReader {
				c.partitionState(1, true)
				// A cancellation after activation cannot make the subscription fail.
				cancel()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				dispatchOnce(c, c.ctx, raw)
			} else {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			}
		}
		if existing.Load() != 3 || added.Load() != 1 || len(c.pending) != 0 {
			t.Fatal(existing.Load(), added.Load(), len(c.pending))
		}
	})
}

type earlyDisconnectReader struct {
	*readerStub
	first   *partitionStub
	offsets chan int64
}

func (r *earlyDisconnectReader) ConsumePartition(_ string, _ int32, offset int64) (sarama.PartitionConsumer, error) {
	r.offsets <- offset
	if r.first != nil {
		p := r.first
		r.first = nil
		return p, nil
	}
	return r.pc, nil
}

func TestBroadcastDisconnectBeforeFirstRecord(t *testing.T) {
	var (
		b  = testBus(t)
		pc = &partitionStub{messages: make(chan *sarama.ConsumerMessage)}
		r  = &earlyDisconnectReader{
			readerStub: &readerStub{pc: &partitionStub{messages: make(chan *sarama.ConsumerMessage)}},
			offsets:    make(chan int64, 2),
			first:      pc,
		}
	)
	b.client = &boundsClient{b.client.(*clientStub)}
	b.consumer = r
	if _, err := b.Subscribe(t.Context(), "paid", func(*eventbus.Event) {}); err != nil {
		t.Fatal(err)
	}
	close(pc.messages)
	for range 2 {
		select {
		case offset := <-r.offsets:
			if offset != 200 {
				t.Fatalf("expected initial high watermark, got %d", offset)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("partition did not open")
		}
	}
}

func TestPublishCreatesTopicOnce(t *testing.T) {
	var (
		b     = testBus(t)
		admin = &adminStub{}
	)
	b.opts.autoCreateTopic = true
	b.clusterAdmin = admin
	if err := b.adminConnector.Open(t.Context(), b.life.Context(), func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := b.Publish(t.Context(), "paid", 1); err != nil {
			t.Fatal(err)
		}
	}
	if admin.calls != 1 || admin.topic != "paid" || admin.validate || len(b.producer.(*producerStub).messages) != 2 {
		t.Fatal("expected one explicit creation and two sends", admin)
	}
}

func TestPublishDisablesBrokerAutoCreation(t *testing.T) {
	broker := sarama.NewMockBroker(t, 1)
	defer broker.Close()
	resp := sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), 1).SetController(1)
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
		"MetadataRequest":    resp,
	})
	b := NewEventbus(WithVersion("2.8.0"), WithAddrs(broker.Addr()), WithPrefix(""), WithAutoCreateTopic(false))
	defer b.Close()
	if err := b.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"ApiVersionsRequest": sarama.NewMockApiVersionsResponse(t),
		"MetadataRequest":    sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), 1).SetController(1).SetLeader("paid", 0, 1),
		"ProduceRequest":     sarama.NewMockProduceResponse(t),
	})
	if err := b.Publish(t.Context(), "paid", 1); err != nil {
		t.Fatal(err)
	}
	for _, ex := range broker.History() {
		if req, ok := ex.Request.(*sarama.MetadataRequest); ok {
			if len(req.Topics) > 0 {
				if req.AllowAutoTopicCreation {
					t.Fatal("metadata request allowed implicit creation")
				}
				return
			}
		}
	}
	t.Fatal("no topic metadata request")
}

// dispatchOnce simulates one delivery followed by reader shutdown.
func dispatchOnce(c *consumer, ctx context.Context, raw []byte) bool {
	var worker driver.DeliveryWorker
	defer worker.Close()
	return c.dispatch(ctx, raw, &worker)
}

func TestBroadcastSnapshot(t *testing.T) {
	var (
		b     = testBus(t)
		c     = newConsumer(b, "a", driver.Broadcast)
		one   = newSubscription(c, nil)
		two   = newSubscription(c, nil)
		three = newSubscription(c, nil)
		add   = func(sub *subscription) {
			t.Helper()
			b.mu.Lock()
			err := c.subscribeLocked(t.Context(), sub)
			b.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
		}
	)
	defer c.cancel()
	c.signal(nil)
	add(one)
	add(two)
	old, _ := c.subscriptions()
	again, _ := c.subscriptions()
	if len(old) != 2 || len(again) != 2 || &old[0] != &again[0] {
		t.Fatal("snapshot was not reused")
	}
	if err := one.Unsubscribe(t.Context()); err != nil {
		t.Fatal(err)
	}
	remaining, _ := c.subscriptions()
	if len(remaining) != 1 || remaining[0] != two {
		t.Fatal("removed subscription still visible")
	}
	add(three)
	current, _ := c.subscriptions()
	if len(current) != 2 || current[0] != two || current[1] != three || old[0] != one || old[1] != two {
		t.Fatal("unexpected mutation of broadcast snapshot")
	}
}
