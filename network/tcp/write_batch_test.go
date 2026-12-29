package tcp

import (
	"bytes"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/core/queue"
)

type batchConn struct {
	net.Conn
	out  bytes.Buffer
	fail bool
}

func (c *batchConn) Write(p []byte) (int, error) {
	if c.fail {
		c.out.Write(p[:1])
		return 1, net.ErrClosed
	}
	return c.out.Write(p)
}

type batchBuffer struct {
	buffer.Buffer
	releases int
}

func (b *batchBuffer) Bytes() []byte {
	panic("custom buffers must be visited without flattening")
}

func (b *batchBuffer) Release() {
	b.releases++
	b.Buffer.Release()
}

func TestBatchWriteReuse(t *testing.T) {
	var (
		c       = &serverConn{connMgr: &serverConnMgr{server: &server{opts: &serverOptions{}}}}
		backing = make(net.Buffers, 8)
	)
	c.queue = queue.NewQueue[buffer.Buffer](8, 0)
	c.netBuffers = backing[:0]

	for _, fail := range []bool{false, true, false} {
		var (
			conn   = &batchConn{fail: fail}
			first  = buffer.NewBytes([]byte("ab"))
			writer = buffer.NewWriterWithCapacity(1)
			parts  = buffer.NewNocopyBuffer([]byte("d"), buffer.NewNocopyBuffer([]byte("e")))
			custom = &batchBuffer{Buffer: buffer.NewNocopyBuffer([]byte("f"), []byte("g"))}
			want   = "abcdefg"
		)
		writer.WriteUint8s('c')
		for _, buf := range []buffer.Buffer{writer, parts, custom} {
			if err := c.queue.Write(buf); err != nil {
				t.Fatal(err)
			}
		}
		c.doBatchWrite(conn, first)
		if fail {
			want = "a"
		}
		if got := conn.out.String(); got != want {
			t.Fatalf("write = %q, want %q", got, want)
		}
		if first.Len() != 0 || writer.Len() != 0 || parts.Len() != 0 || custom.releases != 1 {
			t.Fatal("incorrect buffer release")
		}
		if len(c.netBuffers) != 0 || cap(c.netBuffers) != len(backing) || &c.netBuffers[:1][0] != &backing[0] {
			t.Fatal("lost batch storage")
		}
		for _, p := range backing {
			if p != nil {
				t.Fatal("retained byte slice")
			}
		}
		for _, buf := range c.dueBuffers[:cap(c.dueBuffers)] {
			if buf != nil {
				t.Fatal("retained buffer")
			}
		}
	}
}

func TestSingleSegmentWrite(t *testing.T) {
	var (
		conn  = &batchConn{fail: true}
		parts = net.Buffers{[]byte("ab")}
	)
	if err := writeBatch(&parts, conn); err != net.ErrClosed {
		t.Fatalf("write error = %v", err)
	}
	if len(parts) != 0 || cap(parts) != 1 || parts[:1][0] != nil {
		t.Fatal("single segment retained after partial write")
	}

	conn.fail = false
	parts = append(parts, []byte("cd"))
	if err := writeBatch(&parts, conn); err != nil {
		t.Fatal(err)
	}
	if got := conn.out.String(); got != "acd" {
		t.Fatalf("write = %q, want acd", got)
	}
}

func TestBatchWriteOversized(t *testing.T) {
	var (
		c     = &serverConn{connMgr: &serverConnMgr{server: &server{opts: &serverOptions{}}}}
		conn  = &batchConn{}
		parts = buffer.NewNocopyBuffer()
		end   = &batchBuffer{Buffer: buffer.NewBytes(nil)}
	)
	c.queue = queue.NewQueue[buffer.Buffer](1, 0)
	for range 4*maxBatchWriteNum + 1 {
		parts.Mount([]byte("x"))
	}
	if err := c.queue.Write(end); err != nil {
		t.Fatal(err)
	}
	c.doBatchWrite(conn, parts)
	if conn.out.Len() != 4*maxBatchWriteNum+1 || end.releases != 1 || c.netBuffers != nil {
		t.Fatal("oversized batch was truncated or retained")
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
				c    = &serverConn{connMgr: &serverConnMgr{server: &server{opts: &serverOptions{}}}}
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

type deadlineBatchConn struct {
	batchConn
	deadline time.Time
}

func (c *deadlineBatchConn) SetWriteDeadline(d time.Time) error {
	c.deadline = d
	return nil
}

func TestSingleBytesWrite(t *testing.T) {
	for _, tt := range []struct {
		name string
		fail bool
		want string
	}{
		{"success", false, "ab"},
		{"partial", true, "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const timeout = time.Second
			var (
				q          = queue.NewQueue[buffer.Buffer](1, 0)
				clientSide = &clientConn{queue: q, cli: &client{opts: &clientOptions{writeTimeout: timeout}}}
				serverSide = &serverConn{queue: q, connMgr: &serverConnMgr{server: &server{opts: &serverOptions{writeTimeout: timeout}}}}
			)
			for _, write := range []func(net.Conn, buffer.Buffer){clientSide.doBatchWrite, serverSide.doBatchWrite} {
				var (
					conn  = &deadlineBatchConn{batchConn: batchConn{fail: tt.fail}}
					buf   = buffer.NewBytes([]byte("ab"))
					start = time.Now()
				)
				buf.Delay(2)
				write(conn, buf)
				if conn.out.String() != tt.want || conn.deadline.Before(start.Add(timeout)) || conn.deadline.After(time.Now().Add(timeout)) {
					t.Fatal("invalid write or deadline")
				}
				if buf.Len() != 2 {
					t.Fatal("buffer released twice")
				}
				buf.Release()
				if buf.Len() != 0 {
					t.Fatal("writer did not release its reference")
				}
			}
			if clientSide.dueBuffers != nil || serverSide.dueBuffers != nil || clientSide.netBuffers != nil || serverSide.netBuffers != nil {
				t.Fatal("single write allocated batch storage")
			}
		})
	}
}
