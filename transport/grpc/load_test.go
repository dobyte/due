package grpc_test

import (
	"bufio"
	"bytes"
	"context"
	"flag"
	"fmt"
	"math/bits"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	due "github.com/dobyte/due/transport/grpc/v2"
	"github.com/dobyte/due/v2/registry"
	"github.com/dobyte/due/v2/transport"
	"google.golang.org/grpc"
	pb "google.golang.org/grpc/interop/grpc_testing"
)

var (
	loadListen      = flag.String("load.listen", "", "serve test traffic on this IP")
	loadEndpoints   = flag.String("load.endpoints", "", "comma-separated test server addresses")
	loadChannels    = flag.Int("load.channels", 1, "independent Due transporters sharing one endpoint list")
	loadClientLimit = flag.Int("load.client-limit", 0, "maximum active unary calls per transporter")
	loadLimit       = flag.Int("load.limit", 0, "maximum concurrent RPCs across all channels, zero disables queuing")
	loadSync        = flag.Bool("load.sync", false, "wait for a start signal on stdin after warmup")
	loadDuration    = flag.Duration("load.duration", 0, "opt into a loopback unary load test")
	loadMode        = flag.String("load.mode", "wrr", "direct, random, wrr or ch")
	loadWorkers     = flag.Int("load.workers", 100, "concurrent synchronous RPCs")
	loadSize        = flag.Int("load.bytes", 1024, "payload bytes in each direction")
	loadNodes       = flag.Int("load.nodes", 1, "local TCP servers (direct requires one)")
)

type echoNode struct {
	pb.UnimplementedTestServiceServer
	id string
}

func (s *echoNode) UnaryCall(_ context.Context, req *pb.SimpleRequest) (*pb.SimpleResponse, error) {
	return &pb.SimpleResponse{Payload: req.Payload, ServerId: s.id}, nil
}

func startEchoNode(t *testing.T, tr *due.Transporter, i int) *registry.ServiceInstance {
	t.Helper()
	var (
		id   = strconv.Itoa(i)
		done = make(chan error, 1)
	)
	s, err := tr.NewServer()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterService(&pb.TestService_ServiceDesc, &echoNode{id: id}); err != nil {
		_ = s.Stop()
		t.Fatal(err)
	}
	go func() { done <- s.Start() }()
	t.Cleanup(func() {
		if err := s.Stop(); err != nil {
			t.Error(err)
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return &registry.ServiceInstance{ID: id, State: "work", Services: []string{"echo"}, Endpoint: "grpc://" + s.Addr(), Weight: 1 + i%3}
}

func loadClient(t *testing.T, instances []*registry.ServiceInstance, dialer *loadDialer) transport.Client {
	t.Helper()
	var (
		tr        *due.Transporter
		discovery = &callbackDiscovery{
			watch: func(context.Context) (registry.Watcher, error) { return newMockWatcher(), nil },
			list:  func() ([]*registry.ServiceInstance, error) { return instances, nil },
		}
		target = "discovery://echo"
		opts   = []due.Option{due.WithClientConcurrencyLimit(*loadClientLimit), due.WithClientDialOptions(grpc.WithNoProxy(), grpc.WithContextDialer(dialer.dial))}
	)
	switch *loadMode {
	case "direct":
		if *loadNodes != 1 {
			t.Fatal("direct requires one node")
		}
	case "random":
		opts = append(opts, due.WithClientDispatch(due.Random))
	case "wrr":
		opts = append(opts, due.WithClientDispatch(due.WeightedRoundRobin))
	case "ch":
		opts = append(opts, due.WithClientDispatch(due.ConsistentHash))
	default:
		t.Fatal("unknown load mode")
	}
	if *loadMode != "direct" {
		opts = append(opts, due.WithClientDiscovery(discovery))
	}
	tr = due.NewTransporter(opts...)
	t.Cleanup(func() {
		if err := tr.Close(); err != nil {
			t.Error(err)
		}
	})
	if *loadMode == "direct" {
		target = "direct://" + strings.TrimPrefix(instances[0].Endpoint, "grpc://")
	}
	c, err := tr.NewClient(target)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// Use fresh hash keys during warmup so even the hash ring visits every node.
func warmEcho(t *testing.T, c transport.Client, req *pb.SimpleRequest) {
	t.Helper()
	var (
		seen    = make(map[string]struct{}, *loadNodes)
		service = pb.TestService_ServiceDesc.ServiceName
	)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for i := 0; len(seen) < *loadNodes; i++ {
		var (
			reply pb.SimpleResponse
			key   = due.WithHashKey(ctx, strconv.Itoa(i))
		)
		if err := c.Call(key, service, "UnaryCall", req, &reply, grpc.WaitForReady(true)); err != nil {
			t.Fatalf("warmup reached %d/%d servers: %v", len(seen), *loadNodes, err)
		}
		if !bytes.Equal(req.Payload.Body, reply.GetPayload().GetBody()) {
			t.Fatal("invalid warmup response")
		}
		seen[reply.ServerId] = struct{}{}
	}
}

// Use 32 buckets per power of two and return the inclusive upper bound.
// Fixed shards bound instrumentation memory independently of concurrency.
type latencyHistogram [32 * 32]atomic.Uint64

func (h *latencyHistogram) record(d time.Duration) {
	var (
		us    = uint64((d + time.Microsecond - 1) / time.Microsecond)
		shift = max(0, bits.Len64(us)-6)
	)
	h[min(len(h)-1, shift*32+int(us>>shift))].Add(1)
}

func (h *latencyHistogram) percentile(count, permille uint64) uint64 {
	rank := (count*permille + 999) / 1000
	for i := range h {
		n := h[i].Load()
		if n >= rank {
			shift := max(0, i/32-1)
			return (uint64(i-shift*32+1) << shift) - 1
		}
		rank -= n
	}
	return 0
}

type loadSample struct {
	latency  latencyHistogram
	wait     latencyHistogram
	rpc      latencyHistogram
	success  atomic.Uint64
	failures atomic.Uint64
	first    atomic.Pointer[string]
}

func (s *loadSample) fail(reason string) {
	s.failures.Add(1)
	s.first.CompareAndSwap(nil, &reason)
}

func (h *latencyHistogram) merge(src *latencyHistogram) {
	for i := range src {
		h[i].Add(src[i].Load())
	}
}

func (s *loadSample) run(ctx context.Context, c transport.Client, req *pb.SimpleRequest, until time.Time, slots chan struct{}) {
	var (
		reply   pb.SimpleResponse
		service = pb.TestService_ServiceDesc.ServiceName
	)
	for {
		var (
			err     error
			elapsed time.Duration
			queued  time.Duration
			start   = time.Now()
		)
		if !start.Before(until) || ctx.Err() != nil {
			return
		}
		call, cancel := context.WithTimeout(ctx, 5*time.Second)
		// Admission consumes the same deadline as the RPC, including for callers
		// still in the queue when the load generator stops admitting work.
		if slots != nil {
			select {
			case slots <- struct{}{}:
				queued = time.Since(start)
			case <-call.Done():
				cancel()
				s.fail("admission timeout")
				continue
			}
		}
		err = c.Call(call, service, "UnaryCall", req, &reply)
		elapsed = time.Since(start)
		if slots != nil {
			<-slots
		}
		cancel()
		if err != nil {
			s.fail(err.Error())
			continue
		}
		if !bytes.Equal(reply.GetPayload().GetBody(), req.Payload.Body) {
			s.fail("payload mismatch")
			continue
		}
		s.success.Add(1)
		s.latency.record(elapsed)
		if slots != nil {
			s.wait.record(queued)
			s.rpc.record(elapsed - queued)
		}
	}
}

// TestUnaryLoad exercises shared Due clients over real HTTP/2 connections.
// The measured interval includes draining in-flight requests.
func TestUnaryLoad(t *testing.T) {
	if *loadDuration == 0 {
		t.Skip("set -load.duration to run")
	}
	if *loadClientLimit < 0 || (*loadClientLimit > 0 && *loadLimit != 0) {
		t.Fatal("use a non-negative -load.client-limit without -load.limit")
	}
	if *loadChannels < 1 || *loadChannels > min(16, *loadWorkers) || *loadLimit < 0 || *loadLimit > *loadWorkers {
		t.Fatal("invalid channels or admission limit")
	}
	if *loadDuration < 0 || *loadWorkers < 1 || *loadWorkers > 10000 || *loadSize < 1 || *loadSize > 100<<10 || *loadNodes < 1 || *loadNodes > 128 {
		t.Fatal("invalid load settings")
	}
	var (
		slots     chan struct{}
		dialer    loadDialer
		wait      latencyHistogram
		rpc       latencyHistogram
		wg        sync.WaitGroup
		began     time.Time
		elapsed   time.Duration
		rpcP99    uint64
		attempts  uint64
		success   uint64
		failures  uint64
		first     string
		before    runtime.MemStats
		after     runtime.MemStats
		until     time.Time
		total     latencyHistogram
		ready     = make(chan struct{}, *loadWorkers)
		start     = make(chan struct{})
		samples   = make([]loadSample, min(64, *loadWorkers))
		instances = loadInstances(t)
		clients   = make([]transport.Client, *loadChannels)
		req       = &pb.SimpleRequest{Payload: &pb.Payload{Body: bytes.Repeat([]byte{0x5a}, *loadSize)}}
	)
	for i := range clients {
		clients[i] = loadClient(t, instances, &dialer)
		warmEcho(t, clients[i], req)
	}
	if *loadLimit > 0 {
		// One slot per permitted in-flight RPC. All workers share this budget.
		slots = make(chan struct{}, *loadLimit)
	}

	for i := range *loadWorkers {
		wg.Go(func() {
			ctx := t.Context()
			if *loadMode == "ch" {
				ctx = due.WithHashKey(ctx, strconv.Itoa(i))
			}
			ready <- struct{}{}
			<-start
			samples[i%len(samples)].run(ctx, clients[i%len(clients)], req, until, slots)
		})
	}
	for range *loadWorkers {
		<-ready
	}
	if *loadSync {
		fmt.Println("WARM")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "start" {
			close(start)
			wg.Wait()
			t.Fatal("missing start signal")
		}
	}
	runtime.ReadMemStats(&before)
	began = time.Now()
	until = began.Add(*loadDuration)
	close(start)
	waitForLoad(t, &wg, samples, began)
	elapsed = time.Since(began)
	runtime.ReadMemStats(&after)
	if *loadSync {
		fmt.Println("DRAINED")
		if line, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil || strings.TrimSpace(line) != "stop" {
			t.Fatal("missing stop signal")
		}
	}
	for i := range samples {
		s := &samples[i]
		success += s.success.Load()
		failures += s.failures.Load()
		if reason := s.first.Load(); first == "" && reason != nil {
			first = *reason
		}
		total.merge(&s.latency)
		if slots != nil {
			wait.merge(&s.wait)
			rpc.merge(&s.rpc)
		}
	}
	attempts = max(uint64(1), success+failures)
	t.Logf("mode=%s nodes=%d workers=%d bytes=%d elapsed=%.3fs ok=%d failed=%d qps=%.1f p50_us=%d p99_us=%d p999_us=%d B/op=%d allocs/op=%d gc=%d gc_pause_ms=%.2f heap_MiB=%.1f goroutines=%d",
		*loadMode, *loadNodes, *loadWorkers, *loadSize, elapsed.Seconds(), success, failures, float64(success)/elapsed.Seconds(),
		total.percentile(success, 500), total.percentile(success, 990), total.percentile(success, 999),
		(after.TotalAlloc-before.TotalAlloc)/attempts, (after.Mallocs-before.Mallocs)/attempts, after.NumGC-before.NumGC, float64(after.PauseTotalNs-before.PauseTotalNs)/1e6, float64(after.HeapAlloc)/(1<<20), runtime.NumGoroutine())
	rpcP99 = total.percentile(success, 990)
	if slots != nil {
		rpcP99 = rpc.percentile(success, 990)
	}
	t.Logf("channels=%d dials=%d limit=%d client_limit=%d wait_p99_us=%d rpc_p99_us=%d", len(clients), dialer.opened.Load(), *loadLimit, *loadClientLimit, wait.percentile(success, 990), rpcP99)
	if failures > 0 || success == 0 {
		t.Fatalf("RPC load failed: %s", first)
	}
}

func waitForLoad(t *testing.T, wg *sync.WaitGroup, samples []loadSample, began time.Time) {
	if *loadDuration < time.Minute {
		wg.Wait()
		return
	}
	var (
		done   = make(chan struct{})
		ticker = time.NewTicker(time.Minute)
	)
	defer ticker.Stop()
	go func() { wg.Wait(); close(done) }()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			var (
				mem      runtime.MemStats
				success  uint64
				failures uint64
			)
			for i := range samples {
				success += samples[i].success.Load()
				failures += samples[i].failures.Load()
			}
			runtime.ReadMemStats(&mem)
			t.Logf("progress=%.1fs ok=%d failed=%d heap_MiB=%.1f gc=%d goroutines=%d", time.Since(began).Seconds(), success, failures, float64(mem.HeapAlloc)/(1<<20), mem.NumGC, runtime.NumGoroutine())
		}
	}
}

func TestLoadLatencyBounds(t *testing.T) {
	var h latencyHistogram
	for range 989 {
		h.record(63 * time.Microsecond)
	}
	for range 9 {
		h.record(64 * time.Microsecond)
	}
	h.record(127 * time.Microsecond)
	h.record(5 * time.Second)
	for _, tt := range []struct {
		permille uint64
		want     uint64
	}{
		{500, 63}, {990, 65}, {999, 127}, {1000, 5111807},
	} {
		if got := h.percentile(1000, tt.permille); got != tt.want {
			t.Errorf("permille %d: got %d us, want %d us", tt.permille, got, tt.want)
		}
	}
}

func TestLoadAdmissionTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			sample  loadSample
			slots   = make(chan struct{}, 1)
			started = time.Now()
		)
		slots <- struct{}{}
		// No client should be called when the queue consumes the whole deadline.
		sample.run(t.Context(), nil, nil, started.Add(time.Second), slots)
		if time.Since(started) != 5*time.Second || sample.failures.Load() != 1 || sample.success.Load() != 0 || len(slots) != 1 {
			t.Fatal("waiting for admission did not respect the call deadline")
		}
	})
}
