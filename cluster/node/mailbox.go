package node

import (
	"context"
	"sync/atomic"

	"github.com/dobyte/due/v2/errors"
)

type mailboxPressure struct {
	stop     chan struct{}
	waits    atomic.Uint64
	timeouts atomic.Uint64
	failed   atomic.Uint64
}

func (a *Actor) mailboxPressure() *mailboxPressure {
	if p := a.pressure.Load(); p != nil {
		return p
	}
	p := &mailboxPressure{stop: make(chan struct{})}
	if a.pressure.CompareAndSwap(nil, p) {
		return p
	}
	return a.pressure.Load()
}

// Called under the actor read lock. Publish stop before checking started so
// destruction either sees the signal or has already changed the state.
func (a *Actor) waitForMailbox(ctx Context) error {
	var (
		err      error
		delivery = context.Background()
		p        = a.mailboxPressure()
	)
	if !a.started() {
		return errors.ErrActorNotStarted
	}
	if a.scheduler != nil {
		delivery = a.scheduler.delivery
	}
	p.waits.Add(1)
	err = a.messageQueue.WriteContext(delivery, ctx, p.stop)
	if err == errors.ErrWriteTimeout {
		p.timeouts.Add(1)
	}
	return err
}

// ActorQueueStats summarizes message queues of live actors of one kind.
// Counters cover the lifetime of those actors only. Failed includes Timeouts.
type ActorQueueStats struct {
	Actors   int
	Queued   int
	Capacity int
	Waits    uint64 // Writes that encountered a full queue and entered the waiting path.
	Timeouts uint64
	Failed   uint64
}

// ActorQueueStats samples message queue pressure by kind without stopping dispatch.
// The snapshot is approximate and costs one visit per registered actor.
func (p *Proxy) ActorQueueStats() map[string]ActorQueueStats {
	stats := make(map[string]ActorQueueStats)
	p.node.scheduler.actors.Range(func(_, v any) bool {
		var (
			a     = v.(*Actor)
			kind  = a.Kind()
			group = stats[kind]
			ch    = a.messageQueue.Read()
		)
		group.Actors++
		group.Queued += len(ch)
		group.Capacity += cap(ch)
		if pressure := a.pressure.Load(); pressure != nil {
			group.Waits += pressure.waits.Load()
			group.Timeouts += pressure.timeouts.Load()
			group.Failed += pressure.failed.Load()
		}
		stats[kind] = group
		return true
	})
	return stats
}
