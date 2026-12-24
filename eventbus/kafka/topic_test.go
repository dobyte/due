package kafka

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/IBM/sarama"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus/driver"
)

type retryAdmin struct {
	sarama.ClusterAdmin
	calls atomic.Int32
}

func (a *retryAdmin) CreateTopic(string, *sarama.TopicDetail, bool) error {
	if a.calls.Add(1) == 1 {
		return sarama.ErrTopicAuthorizationFailed
	}
	time.Sleep(time.Millisecond)
	return nil
}

func (a *retryAdmin) Close() error { return nil }

type missingTopicProducer struct{ sarama.SyncProducer }

func (missingTopicProducer) SendMessage(*sarama.ProducerMessage) (int32, int64, error) {
	return 0, 0, sarama.ErrUnknownTopicOrPartition
}

func TestTopicRetryAndInvalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			wg    sync.WaitGroup
			b     = testBus(t)
			admin = &retryAdmin{}
			ctx   = t.Context()
		)
		b.opts.autoCreateTopic = true
		b.clusterAdmin = admin
		if err := b.adminConnector.Open(ctx, b.life.Context(), func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		for range 1000 {
			if err := b.send(ctx, b.producer, "a", nil); !errors.Is(err, sarama.ErrTopicAuthorizationFailed) {
				t.Fatal(err)
			}
		}
		if admin.calls.Load() != 1 {
			t.Fatal("cooldown ignored", admin.calls.Load())
		}
		time.Sleep(time.Second)
		for range 32 {
			wg.Go(func() {
				if _, err := b.ensureTopic(ctx, "a"); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		wait, cancel := context.WithCancel(ctx)
		wg.Go(func() {
			if _, err := b.ensureTopic(wait, "a"); !errors.Is(err, context.Canceled) {
				t.Error("waiter", err)
			}
		})
		synctest.Wait()
		cancel()
		wg.Wait()
		if admin.calls.Load() != 2 {
			t.Fatal("concurrent retries", admin.calls.Load())
		}
		if err := b.send(ctx, missingTopicProducer{}, "a", nil); !errors.Is(err, sarama.ErrUnknownTopicOrPartition) {
			t.Fatal(err)
		}
		if err := b.send(ctx, b.producer, "a", nil); err != nil || admin.calls.Load() != 3 || len(b.producer.(*producerStub).messages) != 1 {
			t.Fatal("topic not rechecked", err)
		}
	})
}

func TestTopicFailureEviction(t *testing.T) {
	var (
		cache topicCache
		ready = &topicCheck{channel: "a"}
		old   = &topicCheck{channel: "a"}
	)
	cache.rememberFailure(old)
	cache.entries.Store("a", ready)
	for i := range maxTopicFailures + 1 {
		entry := &topicCheck{channel: strconv.Itoa(i)}
		cache.entries.Store(entry.channel, entry)
		cache.rememberFailure(entry)
	}
	if _, ok := cache.entries.Load("0"); ok {
		t.Fatal("old failure retained")
	}
	if got, _ := cache.entries.Load("a"); got != ready {
		t.Fatal("new check evicted")
	}
}

func TestChannelPrefixAndBusinessTopic(t *testing.T) {
	var (
		b      *Eventbus
		c      *consumer
		client = &clientStub{cfg: sarama.NewConfig()}
	)
	client.cfg.Producer.Return.Successes = true
	b = NewEventbus(WithClient(client), WithPrefix("due:custom:prefix"))
	defer b.Close()
	c = newConsumer(b, "a.b", driver.Broadcast)
	defer c.cancel()
	if c.topic != "a.b" || c.channel != "due.custom.prefix.a.b" || b.doMakeGroupID("a.b") != "due.custom.prefix.queue.a.b" {
		t.Fatal(c.topic, c.channel)
	}
}

func BenchmarkTopicReady(b *testing.B) {
	var (
		ctx   = b.Context()
		bus   = &Eventbus{life: driver.NewLifetime(ctx)}
		entry = &topicCheck{channel: "a", done: make(chan struct{})}
	)
	close(entry.done)
	bus.topics.entries.Store("a", entry)
	for b.Loop() {
		bus.ensureTopic(ctx, "a")
	}
}
