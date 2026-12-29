package gate

import (
	"sync"
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
)

func TestEventWarningWindow(t *testing.T) {
	var (
		p     proxy
		wg    sync.WaitGroup
		start = time.Now()
		w     = &p.missing[cluster.Connect]
	)
	if skipped, ok := w.record(start); !ok || skipped != 0 {
		t.Fatal("missing initial warning")
	}
	for range 64 {
		wg.Go(func() {
			if _, ok := w.record(start.Add(time.Second)); ok {
				t.Error("duplicate warning")
			}
		})
	}
	wg.Wait()
	if skipped, ok := p.missing[cluster.Disconnect].record(start); !ok || skipped != 0 {
		t.Fatal("events share a window")
	}
	if skipped, ok := w.record(start.Add(time.Minute)); !ok || skipped != 64 {
		t.Fatalf("suppressed=%d logged=%v", skipped, ok)
	}
	if skipped, ok := w.record(start.Add(2 * time.Minute)); !ok || skipped != 0 {
		t.Fatal("stale count")
	}
	w.record(start.Add(2 * time.Minute))
	if w.drain() != 1 || w.drain() != 0 {
		t.Fatal("unexpected shutdown summary")
	}
}
