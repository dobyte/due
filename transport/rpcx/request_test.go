package rpcx_test

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	rpcx "github.com/dobyte/due/transport/rpcx/v2"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/registry"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
)

type pausedArgs struct {
	start  chan struct{}
	resume chan struct{}
}

func (a *pausedArgs) MarshalMsg(b []byte) ([]byte, error) {
	close(a.start)
	<-a.resume
	return append(b, 1), nil
}

func TestTimeoutDuringEncodingDoesNotSend(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var (
		tr     = rpcx.NewTransporter(rpcx.WithClientPoolSize(1))
		args   = &pausedArgs{start: make(chan struct{}), resume: make(chan struct{})}
		resume = sync.OnceFunc(func() { close(args.resume) })
		done   = make(chan error, 1)
	)
	defer tr.Close()
	defer resume()
	client, err := tr.NewClient("direct://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	go func() { done <- client.Call(ctx, "Assets", "Grant", args, new(int)) }()
	select {
	case <-args.start:
	case <-ctx.Done():
		t.Fatal("encoder did not start")
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("deadline did not unblock call")
	}
	resume()
	if err := listener.SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if conn, err := listener.Accept(); err == nil {
		conn.Close()
		t.Fatal("expired request reached the peer")
	} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
}

func TestSharedCallMetadata(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var (
		tr   = rpcx.NewTransporter(rpcx.WithClientPoolSize(1), rpcx.WithClientFailMode(cli.Failfast))
		req  = map[string]string{"trace": "order1"}
		res  = map[string]string{}
		base = context.WithValue(context.WithValue(t.Context(), share.ReqMetaDataKey, req), share.ResMetaDataKey, res)
		done = make(chan error, 8)
	)
	defer tr.Close()
	client, err := tr.NewClient("direct://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(base, 4*time.Second)
	defer cancel()
	for range cap(done) {
		go func() { done <- client.Call(ctx, "Assets", "Read", 1, new(int)) }()
	}
	if err := listener.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for i := range cap(done) + 1 {
		if i == cap(done) {
			for range cap(done) {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			for j := range cap(done) {
				if res[strconv.Itoa(j)] != "ok" {
					t.Fatalf("lost response metadata %v", res)
				}
			}
			if len(req) != 1 {
				t.Fatalf("mutated request metadata %v", req)
			}
			go func() { done <- client.Call(base, "Assets", "Read", 1, new(int)) }()
		}
		msg := protocol.NewMessage()
		if err := msg.Decode(conn); err != nil {
			t.Fatal(err)
		}
		if msg.Metadata["trace"] != "order1" || (msg.Metadata[share.ServerTimeout] != "") != (i < cap(done)) {
			t.Fatalf("request %d metadata %v", i, msg.Metadata)
		}
		msg.SetMessageType(protocol.Response)
		msg.Metadata = map[string]string{strconv.Itoa(i): "ok"}
		if _, err := msg.WriteTo(conn); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type hashDirectory struct {
	*mockDiscovery
	all []*registry.ServiceInstance
}

func (d *hashDirectory) Services(context.Context, string) ([]*registry.ServiceInstance, error) {
	return d.all, nil
}

func TestConsistentHashAcrossPool(t *testing.T) {
	var (
		wg      sync.WaitGroup
		backend int
		d       = &hashDirectory{mockDiscovery: &mockDiscovery{watcher: newMockWatcher()}}
		tr      = rpcx.NewTransporter(rpcx.WithClientDiscovery(d), rpcx.WithClientDispatch(rpcx.ConsistentHash), rpcx.WithClientPoolSize(10))
	)
	defer wg.Wait()
	for i := range 5 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		d.all = append(d.all, &registry.ServiceInstance{
			ID: strconv.Itoa(i), State: "work", Endpoint: "rpcx://" + listener.Addr().String(), Services: []string{"assets"},
		})
		wg.Go(func() {
			for {
				conn, err := listener.Accept()
				if err != nil {
					return
				}
				wg.Go(func() {
					defer conn.Close()
					if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
						return
					}
					for {
						msg := protocol.NewMessage()
						if msg.Decode(conn) != nil {
							return
						}
						msg.SetMessageType(protocol.Response)
						msg.Payload = []byte{byte(i)}
						if _, err := msg.WriteTo(conn); err != nil {
							return
						}
					}
				})
			}
		})
	}
	defer tr.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for i := range 20 {
		client, err := tr.NewClient("discovery://assets")
		if err != nil {
			t.Fatal(err)
		}
		var id int
		if err := client.Call(ctx, "assets", "Read", uint64(77), &id); err != nil {
			t.Fatal(err)
		}
		if i > 0 && backend != id {
			t.Fatalf("same argument routed to %d and %d", backend, id)
		}
		backend = id
	}
}
