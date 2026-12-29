package grpc_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	due "github.com/dobyte/due/transport/grpc/v2"
	"github.com/dobyte/due/v2/registry"
)

// The peer protocol uses stdin for control. Only enable it in an isolated
// test network. No listener is created by a normal go test.
func TestUnaryLoadPeer(t *testing.T) {
	if *loadListen == "" {
		t.Skip("set -load.listen to serve test traffic")
	}
	ip, err := netip.ParseAddr(*loadListen)
	if err != nil || (!ip.IsLoopback() && !ip.IsPrivate()) || *loadNodes < 1 || *loadNodes > 128 {
		t.Fatal("expected a private or loopback IP and 1..128 nodes")
	}
	var (
		before    runtime.MemStats
		after     runtime.MemStats
		tr        = due.NewTransporter(due.WithServerAddr(netip.AddrPortFrom(ip, 0).String()))
		addresses = make([]string, *loadNodes)
		input     = bufio.NewScanner(os.Stdin)
	)
	t.Cleanup(func() {
		if err := tr.Close(); err != nil {
			t.Error(err)
		}
	})
	for i := range addresses {
		instance := startEchoNode(t, tr, i)
		addresses[i] = strings.TrimPrefix(instance.Endpoint, "grpc://")
	}
	fmt.Println("ENDPOINTS", strings.Join(addresses, ","))
	if !input.Scan() || input.Text() != "start" {
		t.Fatal("missing start signal")
	}
	runtime.ReadMemStats(&before)
	fmt.Println("MEASURING")
	if !input.Scan() || input.Text() != "stop" {
		t.Fatal("missing stop signal")
	}
	runtime.ReadMemStats(&after)
	fmt.Printf("PEER alloc_bytes=%d allocs=%d gc=%d gc_pause_ms=%.2f\n", after.TotalAlloc-before.TotalAlloc, after.Mallocs-before.Mallocs, after.NumGC-before.NumGC, float64(after.PauseTotalNs-before.PauseTotalNs)/1e6)
}

// Count successful dials without adding an RPC stats handler to the hot path.
type loadDialer struct {
	opened atomic.Uint64
	dialer net.Dialer
}

func (d *loadDialer) dial(ctx context.Context, addr string) (net.Conn, error) {
	conn, err := d.dialer.DialContext(ctx, "tcp", addr)
	if err == nil {
		d.opened.Add(1)
	}
	return conn, err
}

func loadInstances(t *testing.T) []*registry.ServiceInstance {
	t.Helper()
	var (
		instances = make([]*registry.ServiceInstance, *loadNodes)
		endpoints = strings.Split(*loadEndpoints, ",")
	)
	if *loadEndpoints == "" {
		tr := due.NewTransporter(due.WithServerAddr("127.0.0.1:0"))
		t.Cleanup(func() {
			if err := tr.Close(); err != nil {
				t.Error(err)
			}
		})
		for i := range instances {
			instances[i] = startEchoNode(t, tr, i)
		}
		return instances
	}

	if len(endpoints) != len(instances) {
		t.Fatal("endpoint count must match -load.nodes")
	}
	for i, raw := range endpoints {
		ep, err := netip.ParseAddrPort(raw)
		if err != nil || ep.Port() == 0 || (!ep.Addr().IsLoopback() && !ep.Addr().IsPrivate()) {
			t.Fatal("expected private or loopback endpoints")
		}
		instances[i] = &registry.ServiceInstance{ID: strconv.Itoa(i), State: "work", Services: []string{"echo"}, Endpoint: "grpc://" + raw, Weight: 1 + i%3}
	}
	return instances
}
