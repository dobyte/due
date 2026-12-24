package kafka

import (
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/IBM/sarama"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus/driver"
)

type offsetClient struct{ *clientStub }

func (*offsetClient) GetOffset(_ string, p int32, _ int64) (int64, error) { return int64(p) + 10, nil }

type openingReader struct {
	*readerStub
	fail   int32
	delay  time.Duration
	opened atomic.Int32
	closed atomic.Int32
}

type trackedReader struct {
	*partitionStub
	owner *openingReader
}

func (p *trackedReader) Close() error { p.owner.closed.Add(1); return nil }

func (r *openingReader) ConsumePartition(_ string, p int32, offset int64) (sarama.PartitionConsumer, error) {
	if offset != int64(p)+10 {
		return nil, sarama.ErrOffsetOutOfRange
	}
	time.Sleep(r.delay)
	if p == r.fail {
		return nil, sarama.ErrUnknownTopicOrPartition
	}
	r.opened.Add(1)
	return &trackedReader{partitionStub: &partitionStub{}, owner: r}, nil
}

func TestPartitionOpenLimitAndCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			b     = testBus(t)
			c     = newConsumer(b, "a", driver.Broadcast)
			r     = &openingReader{readerStub: &readerStub{}, fail: -1, delay: time.Second}
			parts = make([]int32, partitionOpenLimit*2)
			start = time.Now()
		)
		defer c.cancel()
		b.client = &offsetClient{b.client.(*clientStub)}
		b.consumer = r
		for i := range parts {
			parts[i] = int32(i)
		}
		opens, err := c.openPartitions(parts, partitionOpenLimit)
		if err != nil || len(opens) != len(parts) || time.Since(start) != 2*time.Second {
			t.Fatal(len(opens), time.Since(start), err)
		}
		for i, open := range opens {
			if open.offset != int64(i)+10 {
				t.Fatal("wrong offset", i, open.offset)
			}
			_ = open.reader.Close()
		}
		r.fail = 1
		if opens, err = c.openPartitions(parts, partitionOpenLimit); !errors.Is(err, sarama.ErrUnknownTopicOrPartition) || len(opens) > 0 || r.opened.Load() != r.closed.Load() {
			t.Fatal("partial failure leaked readers", r.opened.Load(), r.closed.Load(), err)
		}
		r.fail = -1
		time.AfterFunc(time.Second/2, c.cancel)
		if opens, err = c.openPartitions(parts, partitionOpenLimit); !errors.Is(err, c.ctx.Err()) || len(opens) > 0 || r.opened.Load() != r.closed.Load() {
			t.Fatal("cancellation leaked readers", err)
		}
	})
}

func BenchmarkOpenPartitions(b *testing.B) {
	for _, limit := range []int{1, 4, 8} {
		b.Run(strconv.Itoa(limit), func(b *testing.B) {
			var (
				parts  = make([]int32, 32)
				reader = &openingReader{delay: time.Millisecond, fail: -1}
				bus    = &Eventbus{opts: &options{}, life: driver.NewLifetime(b.Context()), client: &offsetClient{}, consumer: reader}
				c      = newConsumer(bus, "a", driver.Broadcast)
			)
			defer c.cancel()
			for i := range parts {
				parts[i] = int32(i)
			}
			for b.Loop() {
				opens, err := c.openPartitions(parts, limit)
				if err != nil {
					b.Fatal(err)
				}
				for _, open := range opens {
					_ = open.reader.Close()
				}
			}
		})
	}
}
