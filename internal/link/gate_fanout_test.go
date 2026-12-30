package link

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/gate"
	"github.com/dobyte/due/v2/packet"
	"github.com/dobyte/due/v2/registry"
)

func TestNoAckBoundedMulticast(t *testing.T) {
	const n = 4 * maxNoAckWorkers
	var (
		linker  *GateLinker
		wg      sync.WaitGroup
		active  atomic.Int64
		calls   atomic.Int64
		peak    atomic.Int64
		result  error
		ready   = make(chan struct{}, n)
		resume  = make(chan struct{})
		opts    = baseLinkOptions()
		targets = make([]int64, n)
		msg     = buffer.NewBytes([]byte("payload"))
		timer   = time.NewTimer(3 * time.Second)
	)
	defer timer.Stop()
	for i := range targets {
		targets[i] = int64(i + 1)
	}
	opts.Locator = &locatorStub{locateGateFn: func(context.Context, int64) (string, error) {
		current := active.Add(1)
		for old := peak.Load(); old < current && !peak.CompareAndSwap(old, current); old = peak.Load() {
		}
		calls.Add(1)
		ready <- struct{}{}
		<-resume
		active.Add(-1)
		return "", errors.ErrNotFoundUserLocation
	}}
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	msg.Delay(n)
	wg.Go(func() {
		_, result = linker.doMulticast(t.Context(), cluster.User, targets, false, msg, false)
	})
	for range maxNoAckWorkers {
		select {
		case <-ready:
		case <-timer.C:
			close(resume)
			wg.Wait()
			t.Fatal("workers never reached the barrier")
		}
	}
	close(resume)
	wg.Wait()
	if result != errors.ErrNotFoundUserLocation || peak.Load() != maxNoAckWorkers || calls.Load() != n || msg.Len() != 0 {
		t.Fatal(result, peak.Load(), calls.Load(), msg.Len())
	}
}

func TestNoAckPartialMulticast(t *testing.T) {
	const n = maxNoAckWorkers * 4
	var (
		linker  *GateLinker
		visits  [n]atomic.Int32
		opts    = baseLinkOptions()
		targets = make([]int64, 0, n+1)
		locator = &locatorStub{locateGateFn: func(_ context.Context, uid int64) (string, error) {
			if uid%4 == 0 {
				return "", errors.ErrNotFoundUserLocation
			}
			if uid%2 == 0 {
				return "even", nil
			}
			return "odd", nil
		}}
		receiver = func(parity int64) *gateProviderStub {
			return &gateProviderStub{pushFn: func(_ context.Context, _ cluster.Session, uid int64, _ bool, _ buffer.Buffer) error {
				if uid < 1 || uid > n || uid%2 != parity {
					t.Errorf("unexpected uid %d on gate %d", uid, parity)
					return nil
				}
				visits[uid-1].Add(1)
				return nil
			}}
		}
		first  = receiver(1)
		second = receiver(0)
	)
	_, odd := startGateServer(t, first)
	_, even := startGateServer(t, second)
	opts.Locator = locator
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	linker.dispatcher.ReplaceServices(gateService("odd", odd), gateService("even", even))
	for i := range n {
		targets = append(targets, int64(i+1))
	}
	targets = append(targets, 1)
	total, err := linker.Multicast(t.Context(), &MulticastArgs{
		Kind: cluster.User, Targets: targets, Message: &Message{Route: 1, Data: []byte("hello")},
	})
	if err != nil || total != 0 {
		t.Fatal(total, err)
	}
	if !waitFor(t, 3*time.Second, func() bool {
		var received int32
		for i := range visits {
			received += visits[i].Load()
		}
		return received == n-n/4+1
	}) {
		t.Fatal("missing no-ACK deliveries")
	}
	for i := range visits {
		want := int32(1)
		if i == 0 {
			want = 2
		} else if (i+1)%4 == 0 {
			want = 0
		}
		if got := visits[i].Load(); got != want {
			t.Fatal(i+1, got, want)
		}
	}
}

// collector accumulates the payloads a gate provider receives.
type collector struct {
	mu       sync.Mutex
	payloads [][]byte
}

// record stores a copy of the payload carried by buf.
func (c *collector) record(buf buffer.Buffer) {
	c.mu.Lock()
	c.payloads = append(c.payloads, append([]byte(nil), buf.Bytes()...))
	c.mu.Unlock()
}

// snapshot returns the number of recorded payloads and the payloads themselves.
func (c *collector) snapshot() (int, [][]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.payloads), append([][]byte(nil), c.payloads...)
}

// waitPayloads waits until the collector holds want payloads and reports them.
func (c *collector) waitPayloads(t *testing.T, want int) [][]byte {
	t.Helper()

	if !waitFor(t, 3*time.Second, func() bool {
		n, _ := c.snapshot()
		return n == want
	}) {
		n, _ := c.snapshot()
		t.Fatalf("collected payloads = %d, want %d", n, want)
	}

	_, payloads := c.snapshot()

	return payloads
}

// assertIdenticalPayloads fails when the payloads are empty or are not byte identical, which would
// mean that concurrent encoding of the shared buffer produced inconsistent results.
func assertIdenticalPayloads(t *testing.T, payloads [][]byte) {
	t.Helper()

	for i, payload := range payloads {
		if len(payload) == 0 {
			t.Fatalf("payload %d is empty", i)
		}
		if !bytes.Equal(payload, payloads[0]) {
			t.Errorf("payload %d differs from payload 0: %q vs %q", i, payload, payloads[0])
		}
	}
}

// TestGateLinkerBroadcastFanOut covers segmented messages with and without ACKs.
func TestGateLinkerBroadcastFanOut(t *testing.T) {
	tests := []struct {
		name      string
		ack       bool
		wantTotal int64
	}{
		{name: "ack", ack: true, wantTotal: 6}, // two gates, the stub reports three sessions each
		{name: "no ack", ack: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collected := &collector{}
			capture := func(_ context.Context, _ cluster.Session, _ bool, buf buffer.Buffer) (int64, error) {
				collected.record(buf)
				return 3, nil
			}

			first := &gateProviderStub{broadcastFn: capture}
			second := &gateProviderStub{broadcastFn: capture}
			_, addr1 := startGateServer(t, first)
			_, addr2 := startGateServer(t, second)

			linker := NewGateLinker(context.Background(), baseLinkOptions())
			defer linker.Close()
			linker.dispatcher.ReplaceServices(gateService("gate-1", addr1), gateService("gate-2", addr2))

			total, err := linker.Broadcast(context.Background(), &BroadcastArgs{
				Kind:    cluster.Conn,
				Message: &Message{Route: 1, Data: []byte("hello")},
				Ack:     tt.ack,
			})
			if err != nil {
				t.Fatalf("Broadcast failed: %v", err)
			}
			if total != tt.wantTotal {
				t.Errorf("total = %d, want %d", total, tt.wantTotal)
			}

			if !waitFor(t, 3*time.Second, func() bool {
				return first.broadcastCount.Load() == 1 && second.broadcastCount.Load() == 1
			}) {
				t.Fatalf("broadcast counts = (%d, %d), want (1, 1)", first.broadcastCount.Load(), second.broadcastCount.Load())
			}

			assertIdenticalPayloads(t, collected.waitPayloads(t, 2))
		})
	}
}

// TestGateLinkerPublishFanOut covers segmented messages with and without ACKs.
func TestGateLinkerPublishFanOut(t *testing.T) {
	tests := []struct {
		name      string
		ack       bool
		wantTotal int64
	}{
		{name: "ack", ack: true, wantTotal: 4}, // two gates, the stub reports two sessions each
		{name: "no ack", ack: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			collected := &collector{}
			capture := func(_ context.Context, _ string, _ bool, buf buffer.Buffer) (int64, error) {
				collected.record(buf)
				return 2, nil
			}

			first := &gateProviderStub{publishFn: capture}
			second := &gateProviderStub{publishFn: capture}
			_, addr1 := startGateServer(t, first)
			_, addr2 := startGateServer(t, second)

			linker := NewGateLinker(context.Background(), baseLinkOptions())
			defer linker.Close()
			linker.dispatcher.ReplaceServices(gateService("gate-1", addr1), gateService("gate-2", addr2))

			total, err := linker.Publish(context.Background(), &PublishArgs{
				Channel: "room",
				Message: &Message{Route: 1, Data: []byte("hello")},
				Ack:     tt.ack,
			})
			if err != nil {
				t.Fatalf("Publish failed: %v", err)
			}
			if total != tt.wantTotal {
				t.Errorf("total = %d, want %d", total, tt.wantTotal)
			}

			if !waitFor(t, 3*time.Second, func() bool {
				return first.publishCount.Load() == 1 && second.publishCount.Load() == 1
			}) {
				t.Fatalf("publish counts = (%d, %d), want (1, 1)", first.publishCount.Load(), second.publishCount.Load())
			}

			assertIdenticalPayloads(t, collected.waitPayloads(t, 2))
		})
	}
}

func TestNoAckFanoutPackets(t *testing.T) {
	t.Run("single", func(t *testing.T) { testNoAckFanoutPackets(t, 1) })
	t.Run("shared", func(t *testing.T) { testNoAckFanoutPackets(t, 2) })
}

func testNoAckFanoutPackets(t *testing.T, gates int) {
	t.Helper()
	const count = 32
	var (
		received = make([]collector, gates)
		services = make([]*registry.ServiceInstance, gates)
		l        = newGateLinker()
		msg      = &Message{Route: 3, Data: &benchPayload{Message: "shared"}}
	)
	defer l.Close()
	for i := range received {
		_, addr := startGateServer(t, &gateProviderStub{
			broadcastFn: func(_ context.Context, kind cluster.Session, disconnect bool, buf buffer.Buffer) (int64, error) {
				if kind != cluster.User || !disconnect {
					t.Error("wrong broadcast options")
				}
				received[i].record(buf)
				return 0, nil
			},
			publishFn: func(_ context.Context, channel string, disconnect bool, buf buffer.Buffer) (int64, error) {
				if channel != "room" || disconnect {
					t.Error("wrong publish options")
				}
				received[i].record(buf)
				return 0, nil
			},
		})
		services[i] = gateService(strconv.Itoa(i), addr)
	}
	l.dispatcher.ReplaceServices(services...)
	for i := range count {
		msg.Seq = int32(i + 1)
		if _, err := l.Broadcast(t.Context(), &BroadcastArgs{Kind: cluster.User, Disconnect: true, Message: msg}); err != nil {
			t.Fatal(err)
		}
		if _, err := l.Publish(t.Context(), &PublishArgs{Channel: "room", Message: msg}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range received {
		for j, data := range received[i].waitPayloads(t, 2*count) {
			route, seq, _, err := packet.ExtractMessage(buffer.NewBytes(data))
			if err != nil || route != msg.Route || seq != int32(j/2+1) {
				t.Fatalf("gate %d packet %d: route=%d seq=%d err=%v", i, j, route, seq, err)
			}
		}
	}
	if _, err := l.Publish(t.Context(), &PublishArgs{Channel: strings.Repeat("x", 256), Message: msg}); !errors.Is(err, errors.ErrInvalidArgument) {
		t.Fatalf("invalid channel: %v", err)
	}
}

func TestNoAckFanoutReleasesFailedBuilds(t *testing.T) {
	var (
		l     = newGateLinker()
		body  = buffer.NewBytes([]byte("payload"))
		frame = gate.BroadcastFrame(cluster.Conn, false, body)
	)
	defer l.Close()
	l.dispatcher.ReplaceServices(gateService("a", "127.0.0.1:99999"), gateService("b", "127.0.0.1:99999"))
	if err := l.sendGateFrame(t.Context(), l.dispatcher.Endpoints(), frame); err == nil || body.Len() != 0 {
		t.Fatalf("build failure returned %v, retained %d bytes", err, body.Len())
	}
}

// TestGateLinkerMulticastIndirectFanOut verifies an indirect multicast whose targets are located on
// different gates, so every target is pushed through its own client concurrently.
func TestGateLinkerMulticastIndirectFanOut(t *testing.T) {
	tests := []struct {
		name      string
		ack       bool
		wantTotal int64
	}{
		{name: "ack", ack: true, wantTotal: 2},
		{name: "no ack", ack: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := &gateProviderStub{}
			second := &gateProviderStub{}
			_, addr1 := startGateServer(t, first)
			_, addr2 := startGateServer(t, second)

			linker := newGateLinker()
			linker.dispatcher.ReplaceServices(gateService("gate-1", addr1), gateService("gate-2", addr2))
			linker.sources.Store(int64(200), "gate-1")
			linker.sources.Store(int64(201), "gate-2")

			total, err := linker.Multicast(context.Background(), &MulticastArgs{
				Kind:    cluster.User,
				Targets: []int64{200, 201},
				Message: &Message{Route: 1, Data: []byte("hello")},
				Ack:     tt.ack,
			})
			if err != nil {
				t.Fatalf("Multicast failed: %v", err)
			}
			if total != tt.wantTotal {
				t.Errorf("total = %d, want %d", total, tt.wantTotal)
			}

			if !waitFor(t, 3*time.Second, func() bool {
				return first.pushCount.Load() == 1 && second.pushCount.Load() == 1
			}) {
				t.Fatalf("push counts = (%d, %d), want (1, 1)", first.pushCount.Load(), second.pushCount.Load())
			}
		})
	}
}

func TestIndirectMulticastTargetCounts(t *testing.T) {
	const n = 128
	var (
		visits   [n]atomic.Int32
		linker   = newGateLinker()
		targets  = make([]int64, 0, n+1)
		provider = &gateProviderStub{pushFn: func(_ context.Context, _ cluster.Session, uid int64, _ bool, _ buffer.Buffer) error {
			if uid < 1 || uid > n {
				t.Errorf("unexpected target %d", uid)
				return nil
			}
			visits[uid-1].Add(1)
			return nil
		}}
	)
	_, addr := startGateServer(t, provider)
	t.Cleanup(func() { _ = linker.Close() })
	linker.dispatcher.ReplaceServices(gateService("gate-1", addr))
	for i := range n {
		uid := int64(i + 1)
		linker.sources.Store(uid, "gate-1")
		targets = append(targets, uid)
	}
	// Each occurrence is an independent delivery, including duplicate UIDs.
	targets = append(targets, 1)
	total, err := linker.Multicast(t.Context(), &MulticastArgs{
		Kind: cluster.User, Targets: targets, Ack: true, Message: &Message{Route: 1, Data: []byte("hello")},
	})
	if err != nil || total != n+1 {
		t.Fatal(total, err)
	}
	for i := range visits {
		want := int32(1)
		if i == 0 {
			want++
		}
		if got := visits[i].Load(); got != want {
			t.Errorf("target %d received %d, want %d", i+1, got, want)
		}
	}
}

func TestIndirectMulticastCancel(t *testing.T) {
	const n = 128
	var (
		linker  *GateLinker
		opts    = baseLinkOptions()
		targets = make([]int64, n)
		msg     = buffer.NewBytes([]byte("payload"))
		ready   = make(chan struct{}, n)
		done    = make(chan error, 1)
	)
	for i := range targets {
		targets[i] = int64(i + 1)
	}
	opts.Locator = &locatorStub{locateGateFn: func(ctx context.Context, uid int64) (string, error) {
		ready <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	}}
	linker = NewGateLinker(t.Context(), opts)
	defer linker.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	msg.Delay(n * gateRPCAttempts)
	go func() {
		_, err := linker.doMulticast(ctx, cluster.User, targets, false, msg, true)
		done <- err
	}()
	for range n {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("ACK batch failed to start all lookups")
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled || msg.Len() != 0 {
			t.Fatalf("err=%v retained %d bytes", err, msg.Len())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("caller cancellation did not interrupt all lookups")
	}
}
