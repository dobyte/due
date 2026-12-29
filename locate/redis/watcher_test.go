package redis

import (
	"testing"

	"github.com/dobyte/due/v2/locate"
)

func TestQueueOverflowMarksFirstRetainedEvent(t *testing.T) {
	w := newWatcher(&watcherMgr{ctx: t.Context()}, 1)
	defer w.cancel()
	for i := range cap(w.chEvent) + 2 {
		w.notify(&locate.Event{UID: int64(i + 1)})
	}
	for i := range cap(w.chEvent) {
		events, reset, err := w.NextWithReset()
		if err != nil || reset != (i == 0) || len(events) != 1 || events[0].UID != int64(i+3) {
			t.Fatal(i, events, reset, err)
		}
	}
	w.notify(nil)
	w.notify(&locate.Event{UID: 42})
	if events, err := w.Next(); err != nil || len(events) != 1 || events[0].UID != 42 {
		t.Fatal(events, err)
	}
}
