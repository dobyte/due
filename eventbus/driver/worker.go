package driver

import (
	"context"
	"time"

	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/eventbus"
)

// DeliveryWorker belongs to a single serial reader. Its zero value is ready
// to use. The reader must call Close on exit and must not use it concurrently.
type DeliveryWorker struct {
	jobs    chan delivery
	results chan error
}

type delivery struct {
	ctx      context.Context
	fn       eventbus.ReliableEventHandler
	event    *eventbus.Event
	attempts int
}

func runDeliveries(jobs <-chan delivery, results chan<- error) {
	// Goexit runs this defer without sending a result. The reader treats
	// the closed channel as a terminal failure and replaces the worker.
	defer close(results)
	for job := range jobs {
		results <- invokeAttempts(job.ctx, job.fn, job.event, job.attempts)
	}
}

// Deliver waits for a handler or cancellation of the delivery.
func (w *DeliveryWorker) Deliver(ctx context.Context, fn eventbus.ReliableEventHandler, event *eventbus.Event, attempts int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	w.start(delivery{ctx: ctx, fn: fn, event: event, attempts: attempts})
	select {
	case err, ok := <-w.results:
		return w.result(err, ok)
	case <-ctx.Done():
		w.detach()
		return ctx.Err()
	}
}

// DeliverWithRenewal also checks ownership on each tick. The first result
// is false if cancellation or a failed renewal interrupted the delivery.
func (w *DeliveryWorker) DeliverWithRenewal(ctx context.Context, fn eventbus.ReliableEventHandler, event *eventbus.Event, attempts int, ticks <-chan time.Time, renew func() bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	w.start(delivery{ctx: ctx, fn: fn, event: event, attempts: attempts})
	for {
		select {
		case err, ok := <-w.results:
			return ctx.Err() == nil, w.result(err, ok)
		case <-ctx.Done():
			w.detach()
			return false, ctx.Err()
		case _, ok := <-ticks:
			if !ok || renew == nil || !renew() {
				w.detach()
				return false, ctx.Err()
			}
		}
	}
}

func (w *DeliveryWorker) start(job delivery) {
	if w.jobs == nil {
		w.jobs = make(chan delivery)
		// A detached callback must always be able to report its final result.
		w.results = make(chan error, 1)
		go runDeliveries(w.jobs, w.results)
	}
	w.jobs <- job
}

func (w *DeliveryWorker) result(err error, ok bool) error {
	if !ok {
		*w = DeliveryWorker{}
		return errors.New("event handler exited without returning")
	}
	return err
}

// A callback can close its own bus or outlive cancellation. Retire the
// entire channel pair so a late result cannot reach another delivery.
func (w *DeliveryWorker) detach() {
	close(w.jobs)
	*w = DeliveryWorker{}
}

// Close joins the idle worker. Interrupted callbacks exit independently.
func (w *DeliveryWorker) Close() {
	if w.jobs != nil {
		results := w.results
		w.detach()
		<-results
	}
}
