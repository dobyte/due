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

// A zero-value decoder has no reference to the caller. Pass the rendezvous
// through a test-only channel so the test can pause the SDK's response reader.
type decodeBarrier struct {
	started chan struct{}
	resume  chan struct{}
	done    chan struct{}
}

var replyDecoders = make(chan decodeBarrier, 1)

type pausedReply struct {
	Value int
	Data  []byte
}

func (r *pausedReply) UnmarshalMsg(payload []byte) ([]byte, error) {
	b := <-replyDecoders
	close(b.started)
	<-b.resume
	r.Value = int(payload[0])
	r.Data = append(r.Data[:0], payload...)
	close(b.done)
	return nil, nil
}

func TestCancelDuringReplyDecode(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	var (
		msg      = protocol.NewMessage()
		tr       = rpcx.NewTransporter(rpcx.WithClientPoolSize(1))
		reply    = &pausedReply{Value: 1, Data: []byte{1}}
		done     = make(chan error, 1)
		barrier  = decodeBarrier{started: make(chan struct{}), resume: make(chan struct{}), done: make(chan struct{})}
		resume   = sync.OnceFunc(func() { close(barrier.resume) })
		deadline = time.Now().Add(4 * time.Second)
	)
	defer tr.Close()
	defer resume()
	client, err := tr.NewClient("direct://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	go func() { done <- client.Call(ctx, "Assets", "Read", 1, reply) }()
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	if err := msg.Decode(conn); err != nil {
		t.Fatal(err)
	}
	msg.SetMessageType(protocol.Response)
	msg.Payload = []byte{42}
	replyDecoders <- barrier
	if _, err := msg.WriteTo(conn); err != nil {
		t.Fatal(err)
	}
	select {
	case <-barrier.started:
	case <-ctx.Done():
		t.Fatal("decoder never started")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("call waited for decoder after cancellation")
	}
	reply.Value, reply.Data[0] = 99, 99
	resume()
	select {
	case <-barrier.done:
	case <-time.After(time.Second):
		t.Fatal("decoder never finished")
	}
	if reply.Value != 99 || reply.Data[0] != 99 {
		t.Fatalf("late decode changed reused reply: %+v", reply)
	}
}

type cancelAfterReply struct {
	cancel context.CancelFunc
	value  int
}

func (p *cancelAfterReply) PostCall(_ context.Context, _, _ string, _, reply any, err error) error {
	if err == nil {
		p.value = *reply.(*int)
		p.cancel()
	}
	return nil
}

func TestReplyCancellationPriority(t *testing.T) {
	for _, mode := range []cli.FailMode{cli.Failtry, cli.Failbackup} {
		t.Run(map[cli.FailMode]string{cli.Failtry: "decoded", cli.Failbackup: "unconfirmed"}[mode], func(t *testing.T) {
			listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			var (
				reply    = 1
				tr       = rpcx.NewTransporter(rpcx.WithClientPoolSize(1), rpcx.WithClientFailMode(mode))
				done     = make(chan error, 1)
				deadline = time.Now().Add(4 * time.Second)
				msg      = protocol.NewMessage()
			)
			defer tr.Close()
			client, err := tr.NewClient("direct://" + listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			plugin := &cancelAfterReply{cancel: cancel}
			if mode != cli.Failbackup {
				client.Client().(*cli.OneClient).GetPlugins().Add(plugin)
			}
			go func() { done <- client.Call(ctx, "Assets", "Grant", 1, &reply) }()
			if err := listener.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			conn, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			if err := msg.Decode(conn); err != nil {
				t.Fatal(err)
			}
			if mode == cli.Failbackup {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) || reply != 1 {
					t.Fatal("unconfirmed call changed reply", reply, err)
				}
				return
			}
			msg.SetMessageType(protocol.Response)
			msg.Payload = []byte{42}
			if _, err := msg.WriteTo(conn); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil || plugin.value != 42 || reply != 42 || !errors.Is(ctx.Err(), context.Canceled) {
				t.Fatal("late cancellation hid a successful call", plugin.value, reply, err, ctx.Err())
			}
		})
	}
}
