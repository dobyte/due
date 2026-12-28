package drpc

import (
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
)

func TestClientBatchWriteReuse(t *testing.T) {
	conn, peer := newTCPPair(t)
	var (
		c       = newClientConn(&Client{opts: &ClientOptions{}})
		backing = make(net.Buffers, 8)
		s       = &session{conn: conn, netBuffers: backing[:0]}
		got     = make([]byte, 3)
	)
	if err := peer.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		var (
			first = buffer.NewBytes([]byte("a"))
			parts = buffer.NewNocopyBuffer([]byte("b"), []byte("c"))
		)
		if err := c.queue.Write(parts); err != nil {
			t.Fatal(err)
		}
		if err := c.doBatchWrite(s, first); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(peer, got); err != nil || string(got) != "abc" {
			t.Fatalf("received %q, err = %v", got, err)
		}
		if first.Len() != 0 || parts.Len() != 0 || cap(s.netBuffers) != len(backing) {
			t.Fatal("lost batch storage or failed to release buffers")
		}
	}

	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.doBatchWrite(s, buffer.NewBytes([]byte("closed"))); err == nil {
		t.Fatal("closed connection write succeeded")
	}
	if len(s.netBuffers) != 0 || cap(s.netBuffers) != len(backing) || &s.netBuffers[:1][0] != &backing[0] {
		t.Fatal("lost batch storage on error")
	}
	for _, p := range backing {
		if p != nil {
			t.Fatal("retained byte slice")
		}
	}
	for _, buf := range s.dueBuffers[:cap(s.dueBuffers)] {
		if buf != nil {
			t.Fatal("retained buffer")
		}
	}
}

type discardBatchConn struct{ net.Conn }

func (discardBatchConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func BenchmarkBatchWrite(b *testing.B) {
	for _, size := range []int{1, 4, 16} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			var (
				c    = &ServerConn{ctx: context.Background(), svr: &Server{opts: &ServerOptions{}}}
				buf  = buffer.NewBytes(make([]byte, 4096), true)
				conn = &discardBatchConn{}
			)
			c.queue = queue.NewQueue[buffer.Buffer](maxBatchWriteNum, 0)
			b.ReportAllocs()
			for b.Loop() {
				for range size - 1 {
					if err := c.queue.Write(buf); err != nil {
						b.Fatal(err)
					}
				}
				c.doBatchWrite(conn, buf)
			}
		})
	}
}

func TestBatchSegmentRetention(t *testing.T) {
	const limit = 4 * maxBatchWriteNum
	var (
		conn = &discardBatchConn{}
		dst  = make(net.Buffers, limit, limit+1)
		part = []byte("x")
	)
	for i := range dst {
		dst[i] = part
	}
	if err := writeBatch(&dst, conn); err != nil {
		t.Fatal(err)
	}
	if len(dst) != 0 || cap(dst) != limit {
		t.Fatalf("capacity after rounded growth = %d", cap(dst))
	}
	backing := &dst[:1][0]
	for range limit {
		dst = append(dst, part)
	}
	if err := writeBatch(&dst, conn); err != nil {
		t.Fatal(err)
	}
	if cap(dst) != limit || &dst[:1][0] != backing {
		t.Fatal("batch backing array not reused")
	}
	for range limit + 1 {
		dst = append(dst, part)
	}
	if err := writeBatch(&dst, conn); err != nil {
		t.Fatal(err)
	}
	if dst != nil {
		t.Fatal("oversized batch retained")
	}
}

func BenchmarkBatchSegments(b *testing.B) {
	var (
		dst   net.Buffers
		conn  = &discardBatchConn{}
		parts = buffer.NewNocopyBuffer()
		batch = []buffer.Buffer{parts}
	)
	for range 4 * maxBatchWriteNum {
		parts.Mount([]byte("x"))
	}
	defer parts.Release()
	b.ReportAllocs()
	for b.Loop() {
		collectBatch(&dst, batch)
		if err := writeBatch(&dst, conn); err != nil {
			b.Fatal(err)
		}
	}
}
