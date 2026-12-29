package kafka

import (
	"context"
	"sync"
	"time"

	"github.com/dobyte/due/v2/errors"
)

// Bound negative entries independently of successful topics and in-flight checks.
const maxTopicFailures = 1024

type topicCache struct {
	entries  sync.Map // channel -> *topicCheck
	mu       sync.Mutex
	failures []*topicCheck
	next     int
}

type topicCheck struct {
	channel string
	done    chan struct{}
	// Immutable after done closes. Each retry installs a new check so that
	// eviction and late producer errors cannot remove a newer generation.
	err   error
	retry time.Time
}

func (c *topicCache) rememberFailure(check *topicCheck) {
	c.mu.Lock()
	if len(c.failures) < maxTopicFailures {
		c.failures = append(c.failures, check)
	} else {
		old := c.failures[c.next]
		c.entries.CompareAndDelete(old.channel, old)
		c.failures[c.next] = check
		c.next = (c.next + 1) % maxTopicFailures
	}
	c.mu.Unlock()
}

func (b *Eventbus) ensureTopic(ctx context.Context, channel string) (*topicCheck, error) {
	parent := b.life.Context()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if parent.Err() != nil {
			return nil, errors.ErrIllegalOperation
		}
		if entry, ok := b.topics.entries.Load(channel); ok {
			check := entry.(*topicCheck)
			// A completed check needs no cancellation channel registration.
			select {
			case <-check.done:
			default:
				select {
				case <-check.done:
					continue
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-parent.Done():
					return nil, errors.ErrIllegalOperation
				}
			}
			if check.err == nil || time.Now().Before(check.retry) {
				return check, check.err
			}
			b.topics.entries.CompareAndDelete(channel, check)
			continue
		}
		check := &topicCheck{channel: channel, done: make(chan struct{})}
		if _, loaded := b.topics.entries.LoadOrStore(channel, check); loaded {
			continue
		}
		check.err = b.createTopic(ctx, channel)
		if check.err != nil {
			if ctx.Err() != nil && errors.Is(check.err, ctx.Err()) {
				// A canceled owner's deadline must not poison other callers.
				b.topics.entries.CompareAndDelete(channel, check)
			} else {
				check.retry = time.Now().Add(time.Second)
				b.topics.rememberFailure(check)
			}
		}
		close(check.done)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if parent.Err() != nil {
			return nil, errors.ErrIllegalOperation
		}
		return check, check.err
	}
}
