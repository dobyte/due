package client

import (
	"bytes"
	"context"
	"net"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/dobyte/due/v2/errors"
	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/codec"
	"github.com/smallnest/rpcx/protocol"
	"github.com/smallnest/rpcx/share"
)

func TestMessagePackCompatibility(t *testing.T) {
	type request struct {
		User   int64
		Region string
		Items  []int
	}
	b, err := NewBuilder(t.Context(), &Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	sdk := codec.MsgpackCodec{}
	for _, arg := range []any{
		nil, true, 1, int64(-123), uint(12), uint64(42), float32(1.25), float64(0.5),
		"hello", strings.Repeat("x", 1025), []byte(nil), []byte{1, 2, 3},
		request{42, "east", []int{5, 9}},
	} {
		expected, err := sdk.Encode(arg)
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := b.encode(t.Context(), arg)
		if err != nil {
			t.Fatal(err)
		}
		if got := encoded.(*encodedRequest).data; !bytes.Equal(got, expected) {
			t.Fatalf("%T: got %x want %x", arg, got, expected)
		}
		if arg == nil {
			continue
		}
		var (
			msg = protocol.NewMessage()
			dst = reflect.New(reflect.TypeOf(arg))
		)
		msg.SetSerializeType(protocol.MsgPack)
		msg.Payload = expected
		if err := decodeReply(msg, dst.Interface()); err != nil || !reflect.DeepEqual(dst.Elem().Interface(), arg) {
			t.Fatalf("%T: decoded %v, err=%v", arg, dst.Elem(), err)
		}
	}
}

// A user container need not expose its own callbacks through All.
type customContainer struct{ cli.PluginContainer }

func (*customContainer) DoClientBeforeEncode(msg *protocol.Message) error {
	msg.Metadata["container"] = "active"
	msg.Payload[0] = 7
	return nil
}

func TestCustomContainerPreservesCallbacks(t *testing.T) {
	p := newTestPeer(t, Options{FailMode: cli.Failfast})
	p.client.cli.SetPlugins(&customContainer{PluginContainer: cli.NewPluginContainer()})
	if err := <-p.call(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if msg := p.read(p.accept()); msg.Metadata["container"] != "active" || !bytes.Equal(msg.Payload, []byte{7}) {
		t.Fatalf("missing callback: %v %x", msg.Metadata, msg.Payload)
	}
}

func TestCompressedAttemptsOwnPayload(t *testing.T) {
	b, err := NewBuilder(t.Context(), &Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var (
		payload = bytes.Repeat([]byte{42}, compressionThreshold+1)
		req     = &encodedRequest{ctx: t.Context(), data: payload}
		call    = invocation{client: &Client{builder: b}, service: "Assets", method: "Read", args: req}
	)
	first, err := call.prepare(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := call.prepare(t.Context(), 2)
	if err != nil {
		t.Fatal(err)
	}
	first.Payload[0] = 99
	if first.CompressType() == protocol.None || second.Payload[0] != 42 || payload[0] != 42 {
		t.Fatal("compressed attempts must isolate compressor input")
	}
}

func TestRequestReuseClearsFrame(t *testing.T) {
	var (
		reply int
		done  <-chan error
		msg   *protocol.Message
		conn  net.Conn
		p     = newTestPeer(t, Options{FailMode: cli.Failfast})
		ctx   = context.WithValue(t.Context(), share.ReqMetaDataKey, map[string]string{"trace": "first"})
	)
	if err := p.client.Call(ctx, "Assets", "Large", strings.Repeat("x", 2048), nil); err != nil {
		t.Fatal(err)
	}
	conn = p.accept()
	if first := p.read(conn); first.CompressType() != protocol.Gzip || !first.IsOneway() || first.Metadata["trace"] != "first" {
		t.Fatal("missing initial frame flags")
	}
	done = p.call(t.Context(), &reply)
	msg = p.read(conn)
	if msg.CompressType() != protocol.None || msg.IsOneway() || msg.ServiceMethod != "Read" || msg.Metadata["trace"] != "" || !bytes.Equal(msg.Payload, []byte{1}) {
		t.Fatal("leaked frame state")
	}
	p.respond(conn, msg, 42)
	if err := <-done; err != nil || reply != 42 {
		t.Fatal(err, reply)
	}
}

// Force a canceled sequence and many active sequences through the same
// connection, then deliver the stale frame and all real replies out of order.
func TestPendingReuseWithLateResponses(t *testing.T) {
	const count = 32
	var (
		wg    sync.WaitGroup
		old   <-chan error
		conn  net.Conn
		stale *protocol.Message
		p     = newTestPeer(t, Options{FailMode: cli.Failfast})
	)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	old = p.call(ctx, new(int))
	conn = p.accept()
	stale = p.read(conn)
	cancel()
	if err := <-old; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for range 4 {
		var messages [count]*protocol.Message
		for index := range count {
			wg.Go(func() {
				var reply int
				if err := p.client.Call(t.Context(), "Assets", "Read", index, &reply); err != nil || reply != index {
					t.Errorf("request %d received %d, err=%v", index, reply, err)
				}
			})
		}
		for i := range messages {
			messages[i] = p.read(conn)
		}
		p.respond(conn, stale, 100)
		for i := range count {
			msg := messages[count-1-i]
			p.respond(conn, msg, msg.Payload[0])
		}
		wg.Wait()
		assertNoPending(t, p)
	}
}
