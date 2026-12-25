package nats

import (
	"strconv"
	"testing"

	"github.com/nats-io/nats.go"
)

func TestBindingIndex(t *testing.T) {
	var (
		check func(string, bool)
		b     = NewEventbus(WithUrl("nats://" + startPeer(t, "127.0.0.1:0")))
		conn  = b.current.Load()
		one   = &subscription{ctx: t.Context(), channel: "a.one"}
		two   = &subscription{ctx: t.Context(), channel: "a.one"}
		wild  = &subscription{ctx: t.Context(), channel: "a.*"}
		other = &nats.Conn{}
	)
	defer b.Close()
	if conn == nil {
		t.Fatal("missing connection")
	}
	check = func(channel string, waiting bool) {
		t.Helper()
		ch, err := b.restoring(conn, channel)
		if err != nil || (ch != nil) != waiting {
			t.Fatalf("%s waiting=%v err=%v", channel, ch != nil, err)
		}
	}
	b.setBinding(one, conn, false)
	check("a.one", false)
	b.setBinding(two, other, false)
	check("b.one", false)
	if b.restored.Load() != nil {
		t.Fatal("partial recovery cached as complete")
	}
	check("a.one", true)
	b.setBinding(two, nil, false)
	check("a.one", true)
	b.setBinding(wild, nil, false)
	b.setBinding(two, conn, false)
	check("a.one", true)
	check("a.two", true)
	check("a.two.more", false)
	b.setBinding(wild, nil, true)
	for _, tc := range []struct{ pattern, match, miss string }{
		{"a.two.*.paid", "a.two.x.paid", "a.two.x.more.paid"},
		{"a.two.>", "a.two.x.more", "a.two"},
		{"a.two.>", "a.two.extra", "a.twos.extra"},
		{"*.paid", "order.paid", "order.x.paid"},
		{"*", "order", "order.paid"},
		{">", "order.paid", ""},
	} {
		sub := &subscription{ctx: t.Context(), channel: tc.pattern}
		b.setBinding(sub, nil, false)
		check(tc.match, true)
		if tc.miss != "" {
			check(tc.miss, false)
		}
		b.setBinding(sub, conn, false)
		check(tc.match, false)
		b.setBinding(sub, nil, true)
		if len(b.wildcards) != 0 {
			t.Fatal("stale wildcard binding", tc.pattern)
		}
	}
	check("a.one", false)
	if b.restored.Load() != conn || b.bindings[conn] != 2 {
		t.Fatal("missing completed bindings")
	}
	b.setBinding(one, nil, true)
	b.setBinding(two, nil, false)
	check("a.one", true)
	b.setBinding(two, nil, true)
	check("a.one", false)
	if len(b.active) != 0 || len(b.bindings) != 0 {
		t.Fatal("stale index")
	}
}

func BenchmarkRestoringUnrelated(b *testing.B) {
	benchmarkRestoring(b, "")
}

func BenchmarkRestoringUnrelatedWildcards(b *testing.B) {
	benchmarkRestoring(b, ".*")
}

func benchmarkRestoring(b *testing.B, suffix string) {
	for _, n := range []int{1, 100, 1000, 10000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var (
				conn = &nats.Conn{}
				bus  = &Eventbus{
					active:   make(map[string]map[*subscription]*nats.Conn, n),
					bindings: make(map[*nats.Conn]int),
					changed:  make(chan struct{}),
				}
			)
			for i := range n {
				bus.setBinding(&subscription{ctx: b.Context(), channel: "due:eventbus:room." + strconv.Itoa(i) + suffix}, nil, false)
			}
			for b.Loop() {
				if ch, err := bus.restoring(conn, "due:eventbus:order.paid"); err != nil || ch != nil {
					b.Fatal("unexpected wait")
				}
			}
		})
	}
}
