package client

import (
	"context"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
)

type testPeer struct {
	t        *testing.T
	client   *Client
	listener *net.TCPListener
	deadline time.Time
}

func newTestPeer(t *testing.T, opts Options) *testPeer {
	t.Helper()
	opts.PoolSize = 1
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	b, err := NewBuilder(t.Context(), &opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	c, err := b.Build("direct://" + listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return &testPeer{t: t, client: c, listener: listener, deadline: time.Now().Add(4 * time.Second)}
}

func (p *testPeer) call(ctx context.Context, reply any) <-chan error {
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithDeadline(ctx, p.deadline)
		defer cancel()
		done <- p.client.Call(ctx, "Assets", "Read", 1, reply)
	}()
	return done
}

func (p *testPeer) accept() net.Conn {
	p.t.Helper()
	if err := p.listener.SetDeadline(p.deadline); err != nil {
		p.t.Fatal(err)
	}
	conn, err := p.listener.Accept()
	if err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { conn.Close() })
	if err := conn.SetDeadline(p.deadline); err != nil {
		p.t.Fatal(err)
	}
	return conn
}

func (p *testPeer) read(conn net.Conn) *protocol.Message {
	p.t.Helper()
	msg := protocol.NewMessage()
	if err := msg.Decode(conn); err != nil {
		p.t.Fatal(err)
	}
	return msg
}

func (p *testPeer) respond(conn net.Conn, msg *protocol.Message, value byte) {
	p.t.Helper()
	msg.SetMessageType(protocol.Response)
	msg.Payload = []byte{value}
	msg.Metadata = map[string]string{"trace": strconv.Itoa(int(value))}
	if _, err := msg.WriteTo(conn); err != nil {
		p.t.Fatal(err)
	}
}

type missingBackup struct {
	calls  atomic.Int32
	failed chan struct{}
}

func (p *missingBackup) WrapSelect(next cli.SelectFunc) cli.SelectFunc {
	return func(ctx context.Context, service, method string, args any) string {
		if p.calls.Add(1) == 2 {
			close(p.failed)
			return ""
		}
		return next(ctx, service, method, args)
	}
}

func TestBackupSelectionFailure(t *testing.T) {
	for _, confirm := range []bool{true, false} {
		t.Run(strconv.FormatBool(confirm), func(t *testing.T) {
			var (
				done   <-chan error
				conn   net.Conn
				msg    *protocol.Message
				p      = newTestPeer(t, Options{FailMode: cli.Failbackup})
				plugin = &missingBackup{failed: make(chan struct{})}
				reply  = 99
			)
			p.client.cli.GetPlugins().Add(plugin)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done = p.call(ctx, &reply)
			conn = p.accept()
			msg = p.read(conn)
			select {
			case <-plugin.failed:
			case err := <-done:
				t.Fatal("returned before backup failed", err)
			case <-time.After(time.Second):
				t.Fatal("did not try backup")
			}
			if confirm {
				p.respond(conn, msg, 42)
				if err := <-done; err != nil || reply != 42 {
					t.Fatal("primary response lost", reply, err)
				}
			} else {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) || reply != 99 {
					t.Fatal("unconfirmed response", reply, err)
				}
			}
		})
	}
}

type countedReply int

var decodes atomic.Int32

func (r *countedReply) UnmarshalMsg(data []byte) ([]byte, error) {
	decodes.Add(1)
	*r = countedReply(data[0])
	return nil, nil
}

func TestBackupRetiresPendingCalls(t *testing.T) {
	for _, win := range []bool{true, false} {
		t.Run(strconv.FormatBool(win), func(t *testing.T) {
			var (
				done     <-chan error
				conn     net.Conn
				first    *protocol.Message
				second   *protocol.Message
				next     <-chan error
				expected int32
				p        = newTestPeer(t, Options{FailMode: cli.Failbackup})
				reply    = countedReply(99)
				meta     = make(map[string]string)
			)
			decodes.Store(0)
			p.client.cli.Auth("token")
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), share.ResMetaDataKey, meta))
			defer cancel()
			done = p.call(ctx, &reply)
			conn = p.accept()
			first = p.read(conn)
			second = p.read(conn)
			if first.Metadata[share.AuthKey] != "token" || second.Metadata[share.AuthKey] != "token" {
				t.Fatal("missing auth")
			}
			if win {
				expected = 1
				p.respond(conn, second, 42)
				if err := <-done; err != nil || reply != 42 || meta["trace"] != "42" || meta[share.ServerAddress] == "" {
					t.Fatal(reply, meta, err)
				}
			} else {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) || reply != 99 {
					t.Fatal(reply, err)
				}
				p.respond(conn, second, 7)
			}
			p.respond(conn, first, 8)
			// A later call on the same connection proves that its reader has
			// consumed all preceding frames without running their decoders.
			next = p.call(t.Context(), new(int))
			p.respond(conn, p.read(conn), 1)
			if err := <-next; err != nil || decodes.Load() != expected {
				t.Fatal("late decode", decodes.Load(), err)
			}
		})
	}
}

type metadataPlugin struct{ reject bool }

func (p metadataPlugin) PreCall(ctx context.Context, _, _ string, _ any) error {
	if p.reject {
		return errors.ErrInvalidArgument
	}
	ctx.(*share.Context).SetValue(share.ReqMetaDataKey, map[string]string{"trace": "new"})
	return nil
}

func TestPluginMetadataReplacement(t *testing.T) {
	var (
		done    <-chan error
		msg     *protocol.Message
		p       = newTestPeer(t, Options{FailMode: cli.Failfast})
		plugins = cli.NewPluginContainer()
	)
	plugins.Add(metadataPlugin{})
	p.client.cli.SetPlugins(plugins)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done = p.call(ctx, new(int))
	msg = p.read(p.accept())
	if len(msg.Metadata) != 2 || msg.Metadata["trace"] != "new" || msg.Metadata[share.ServerTimeout] == "" {
		t.Fatal(msg.Metadata)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("plugin disabled cancellation")
	}
}

func TestPluginRejectionReleasesGuard(t *testing.T) {
	var (
		p       = newTestPeer(t, Options{FailMode: cli.Failfast})
		plugins = p.client.cli.GetPlugins().(*routingPlugins)
	)
	plugins.Add(metadataPlugin{reject: true})
	for range 5 {
		if err := <-p.call(t.Context(), new(int)); !errors.Is(err, errors.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	plugins.guard.mu.Lock()
	defer plugins.guard.mu.Unlock()
	if len(plugins.guard.pending) != 0 {
		t.Fatal("retained attempts", len(plugins.guard.pending))
	}
}

func TestHandshakeRespectsDeadline(t *testing.T) {
	var (
		done <-chan error
		conn net.Conn
		p    = newTestPeer(t, Options{CAFile: newCAFile(t), ServerName: "localhost", FailMode: cli.Failtry})
	)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done = p.call(ctx, new(int))
	conn = p.accept()
	// Accept TCP and leave the TLS handshake unanswered.
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-time.After(600 * time.Millisecond):
		t.Fatal("waited for the SDK dial timeout")
	}
}

func TestRetryRefreshesDeadline(t *testing.T) {
	var (
		done   <-chan error
		first  net.Conn
		second net.Conn
		msg    *protocol.Message
		reply  int
		p      = newTestPeer(t, Options{FailMode: cli.Failtry})
	)
	done = p.call(t.Context(), &reply)
	first = p.accept()
	before, err := strconv.Atoi(p.read(first).Metadata[share.ServerTimeout])
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	first.Close()
	second = p.accept()
	msg = p.read(second)
	after, err := strconv.Atoi(msg.Metadata[share.ServerTimeout])
	if err != nil || before-after < 60 || after <= 0 {
		t.Fatal(before, after, err)
	}
	p.respond(second, msg, 42)
	if err := <-done; err != nil || reply != 42 {
		t.Fatal(reply, err)
	}
}

type faultyCodec int

func (*faultyCodec) MarshalMsg([]byte) ([]byte, error)   { panic("broken encoder") }
func (*faultyCodec) UnmarshalMsg([]byte) ([]byte, error) { panic("broken decoder") }

func TestCodecPanicFailsOnlyItsCall(t *testing.T) {
	var (
		done  <-chan error
		conn  net.Conn
		next  <-chan error
		p     = newTestPeer(t, Options{FailMode: cli.Failtry})
		reply = faultyCodec(99)
	)
	if err := p.client.Call(t.Context(), "Assets", "Read", new(faultyCodec), new(int)); err == nil || !strings.Contains(err.Error(), "broken encoder") {
		t.Fatal(err)
	}
	done = p.call(t.Context(), &reply)
	conn = p.accept()
	p.respond(conn, p.read(conn), 42)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "broken decoder") || reply != 99 {
		t.Fatal(reply, err)
	}
	next = p.call(t.Context(), new(int))
	p.respond(conn, p.read(conn), 42)
	if err := <-next; err != nil {
		t.Fatal(err)
	}
}

type alternatePeer struct {
	address string
	calls   atomic.Int32
}

func (s *alternatePeer) WrapSelect(next cli.SelectFunc) cli.SelectFunc {
	return func(ctx context.Context, service, method string, args any) string {
		if s.calls.Add(1) == 1 {
			return next(ctx, service, method, args)
		}
		return s.address
	}
}

func TestFailoverStopsOnServiceError(t *testing.T) {
	var (
		done     <-chan error
		first    net.Conn
		second   net.Conn
		msg      *protocol.Message
		primary  = newTestPeer(t, Options{FailMode: cli.Failover})
		other    = newTestPeer(t, Options{})
		selector = &alternatePeer{address: "tcp@" + other.listener.Addr().String()}
		reply    = 99
	)
	primary.client.cli.GetPlugins().Add(selector)
	done = primary.call(t.Context(), &reply)
	first = primary.accept()
	primary.read(first)
	first.Close()
	second = other.accept()
	msg = other.read(second)
	msg.SetMessageType(protocol.Response)
	msg.SetMessageStatusType(protocol.Error)
	msg.Metadata = map[string]string{protocol.ServiceError: "denied"}
	if _, err := msg.WriteTo(second); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || err.Error() != "denied" || reply != 99 || selector.calls.Load() != 2 {
		t.Fatal("unexpected failover result", err, reply, selector.calls.Load())
	}
}

func TestOneWayCallCompletesAfterWrite(t *testing.T) {
	var (
		done <-chan error
		msg  *protocol.Message
		p    = newTestPeer(t, Options{FailMode: cli.Failfast})
	)
	done = p.call(t.Context(), nil)
	msg = p.read(p.accept())
	if err := <-done; err != nil || !msg.IsOneway() {
		t.Fatal("expected one-way frame", err)
	}
}
