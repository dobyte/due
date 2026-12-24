package kafka

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/IBM/sarama"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
	"github.com/dobyte/due/v2/eventbus/driver"
	"github.com/dobyte/due/v2/utils/xuuid"
)

// Eventbus delivers events through Kafka.
type Eventbus struct {
	opts           *options
	life           *driver.Lifetime
	connector      driver.Connector
	adminConnector driver.Connector
	topics         sync.Map // channel -> *driver.Connector for the first publish
	deadConnector  driver.Connector
	deadProducer   sarama.SyncProducer
	client         sarama.Client
	consumer       sarama.Consumer
	producer       sarama.SyncProducer
	clusterAdmin   sarama.ClusterAdmin
	mu             sync.Mutex
	consumers      map[string]*consumer
}

// Sarama's admin closes the supplied client, unlike its producer and consumer.
type borrowedClient struct{ sarama.Client }

func (borrowedClient) Close() error { return nil }

// NewEventbus creates a Kafka event bus.
func NewEventbus(opts ...Option) *Eventbus {
	var (
		b *Eventbus
		o = defaultOptions()
	)
	for _, opt := range opts {
		opt(o)
	}
	b = &Eventbus{opts: o, life: driver.NewLifetime(o.ctx), consumers: make(map[string]*consumer)}
	_ = b.open(o.ctx)
	return b
}

func (b *Eventbus) open(ctx context.Context) error {
	return b.connector.Open(ctx, b.life.Context(), b.connect)
}

func (b *Eventbus) connect() (err error) {
	var (
		reader   sarama.Consumer
		producer sarama.SyncProducer
		o        = b.opts
		client   = o.client
	)
	if client == nil {
		cfg := sarama.NewConfig()
		// Manage creation explicitly so broker defaults cannot override
		// the configured partition count, replication factor or opt-out.
		cfg.Metadata.AllowAutoTopicCreation = false
		cfg.Consumer.Group.Rebalance.GroupStrategies = []sarama.BalanceStrategy{sarama.NewBalanceStrategyRoundRobin()}
		cfg.Consumer.Offsets.Initial = sarama.OffsetNewest
		cfg.Consumer.Return.Errors = true
		cfg.Producer.Partitioner = sarama.NewHashPartitioner
		cfg.Producer.RequiredAcks = sarama.WaitForAll
		cfg.Producer.Return.Successes = true
		cfg.Producer.Return.Errors = true
		if o.version != "" {
			cfg.Version, err = sarama.ParseKafkaVersion(o.version)
			if err != nil {
				return err
			}
		}
		client, err = sarama.NewClient(o.addrs, cfg)
		if err != nil {
			return err
		}
	}
	defer func() {
		if err != nil {
			if producer != nil {
				_ = producer.Close()
			}
			if reader != nil {
				_ = reader.Close()
			}
			if o.client == nil {
				_ = client.Close()
			}
		}
	}()
	if reader, err = sarama.NewConsumerFromClient(client); err != nil {
		return err
	}
	if producer, err = sarama.NewSyncProducerFromClient(client); err != nil {
		return err
	}
	b.client, b.consumer, b.producer = client, reader, producer
	return nil
}

// Publish creates a new ID for each publish attempt.
func (b *Eventbus) Publish(ctx context.Context, topic string, payload any) error {
	return b.PublishWithID(ctx, topic, xuuid.UUID(), payload)
}

// PublishWithID preserves the supplied ID without deduplicating messages.
func (b *Eventbus) PublishWithID(ctx context.Context, topic, id string, payload any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := driver.Encode(topic, id, payload, time.Now())
	if err != nil {
		return err
	}
	if err = b.life.Begin(ctx); err != nil {
		return err
	}
	defer b.life.End()
	if err = b.open(ctx); err != nil {
		return err
	}
	return b.send(ctx, b.producer, b.doMakeChannel(topic), raw)
}

func (b *Eventbus) send(ctx context.Context, producer sarama.SyncProducer, channel string, raw []byte) error {
	var topic any
	if b.opts.autoCreateTopic {
		var ok bool
		if topic, ok = b.topics.Load(channel); !ok {
			topic, _ = b.topics.LoadOrStore(channel, &driver.Connector{})
		}
		if err := topic.(*driver.Connector).Open(ctx, b.life.Context(), func() error {
			return b.createTopic(ctx, channel)
		}); err != nil {
			if ctx.Err() == nil {
				b.topics.CompareAndDelete(channel, topic)
			}
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, _, err := producer.SendMessage(&sarama.ProducerMessage{Topic: channel, Value: sarama.ByteEncoder(raw)})
	if topic != nil && errors.Is(err, sarama.ErrUnknownTopicOrPartition) {
		// A deleted topic needs a fresh check. Do not replay the publish.
		b.topics.CompareAndDelete(channel, topic)
	}
	return err
}

// Keep legacy fire-and-forget publishing separate from confirmed dead letters.
func (b *Eventbus) openDeadProducer(ctx context.Context) error {
	return b.deadConnector.Open(ctx, b.life.Context(), func() error {
		cfg := *b.client.Config()
		cfg.Producer.RequiredAcks = sarama.WaitForAll
		producer, err := sarama.NewSyncProducerFromClient(&configuredClient{Client: b.client, cfg: cfg})
		if err == nil {
			b.deadProducer = producer
		}
		return err
	})
}

// Controller availability must not block publishing to existing topics.
func (b *Eventbus) openAdmin(ctx context.Context) error {
	return b.adminConnector.Open(ctx, b.life.Context(), func() error {
		admin, err := sarama.NewClusterAdminFromClient(borrowedClient{b.client})
		if err == nil {
			b.clusterAdmin = admin
		}
		return err
	})
}

func (b *Eventbus) createTopic(ctx context.Context, channel string) error {
	if !b.opts.autoCreateTopic {
		return nil
	}
	// Sarama exposes its local metadata here without contacting the controller.
	topics, err := b.client.Topics()
	if err != nil || slices.Contains(topics, channel) {
		return err
	}
	if err := b.openAdmin(ctx); err != nil {
		return err
	}
	err = b.clusterAdmin.CreateTopic(channel, &sarama.TopicDetail{
		NumPartitions: b.opts.partitions, ReplicationFactor: b.opts.replicationFactor,
	}, false)
	if errors.Is(err, sarama.ErrTopicAlreadyExists) {
		return nil
	}
	return err
}

// Subscribe registers a broadcast or balanced handler and waits for readiness.
func (b *Eventbus) Subscribe(ctx context.Context, topic string, handler eventbus.EventHandler, balance ...bool) (eventbus.Subscription, error) {
	if handler == nil {
		return nil, errors.ErrInvalidArgument
	}
	return b.subscribe(ctx, topic, driver.Adapt(handler), driver.LegacyMode(balance))
}

// SubscribeReliable consumes retained messages in a group and retries failed deliveries.
func (b *Eventbus) SubscribeReliable(ctx context.Context, topic string, handler eventbus.ReliableEventHandler) (eventbus.Subscription, error) {
	return b.subscribe(ctx, topic, handler, driver.Reliable)
}

func (b *Eventbus) subscribe(ctx context.Context, topic string, handler eventbus.ReliableEventHandler, mode driver.Mode) (eventbus.Subscription, error) {
	if handler == nil || topic == "" || !utf8.ValidString(topic) {
		return nil, errors.ErrInvalidArgument
	}
	if err := b.life.Begin(ctx); err != nil {
		return nil, err
	}
	defer b.life.End()
	if err := b.open(ctx); err != nil {
		return nil, err
	}

	if mode != driver.Broadcast && b.client.Config().Producer.RequiredAcks == sarama.NoResponse {
		if mode == driver.Reliable {
			return nil, errors.ErrInvalidArgument
		}
		if err := b.openDeadProducer(ctx); err != nil {
			return nil, err
		}
	}
	var (
		c       *consumer
		sub     *subscription
		channel = b.doMakeChannel(topic)
	)
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		b.mu.Lock()
		c = b.consumers[channel]
		if c == nil {
			c = newConsumer(b, channel, mode)
			b.consumers[channel] = c
			b.life.Go(func() { c.run(b.doMakeGroupID(topic)) })
		} else if c.ctx.Err() != nil {
			// A just-canceled reader still owns its partitions until teardown.
			b.mu.Unlock()
			select {
			case <-c.done:
				continue
			case <-wait.Done():
				return nil, wait.Err()
			case <-b.life.Context().Done():
				return nil, errors.ErrIllegalOperation
			}
		} else if c.mode != mode {
			b.mu.Unlock()
			return nil, errors.ErrInvalidArgument
		}
		break
	}
	sub = newSubscription(c, handler)
	err := c.subscribeLocked(wait, sub)
	b.mu.Unlock()

	if err != nil {
		_ = sub.Unsubscribe(ctx)
		return nil, err
	}
	return sub, nil
}

// Close stops subscriptions and releases resources owned by the bus.
func (b *Eventbus) Close() error {
	return b.life.Close(func() error {
		if b.client == nil {
			return nil
		}
		err := b.producer.Close()
		if b.deadProducer != nil {
			if e := b.deadProducer.Close(); err == nil {
				err = e
			}
		}
		if e := b.consumer.Close(); err == nil {
			err = e
		}
		if b.clusterAdmin != nil {
			if e := b.clusterAdmin.Close(); err == nil {
				err = e
			}
		}
		if b.opts.client == nil {
			if e := b.client.Close(); err == nil {
				err = e
			}
		}
		return err
	})
}

func (b *Eventbus) doMakeChannel(topic string) string {
	if b.opts.prefix == "" {
		return topic
	}
	return strings.ReplaceAll(b.opts.prefix, ":", ".") + "." + topic
}

func (b *Eventbus) doMakeGroupID(topic string) string {
	if b.opts.prefix == "" {
		return "due:eventbus:queue:" + topic
	}
	return strings.ReplaceAll(b.opts.prefix, ":", ".") + ".queue." + topic
}
