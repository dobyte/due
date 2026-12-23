package client

import (
	"net"
	"testing"
	"time"

	cli "github.com/smallnest/rpcx/client"
	"github.com/smallnest/rpcx/protocol"
)

// BenchmarkCall measures the full loopback path, including the local
// responder. Keep the same framing and fixture across client revisions.
func BenchmarkCall(b *testing.B) {
	type request struct {
		UserID int64
		Items  []int
		Region string
	}
	for _, tt := range []struct {
		name     string
		mode     cli.FailMode
		args     any
		parallel bool
		frame    bool
	}{
		{"Failtry", cli.Failtry, 1, false, false},
		{"Failbackup", cli.Failbackup, 1, false, false},
		{"Struct", cli.Failtry, &request{42, []int{1, 2, 3}, "east"}, false, false},
		{"Parallel", cli.Failtry, 1, true, false},
		{"ParallelFrame", cli.Failtry, 1, true, true},
	} {
		b.Run(tt.name, func(b *testing.B) {
			var (
				reply int
				c     = benchmarkClient(b, tt.mode, tt.frame)
				ctx   = b.Context()
				call  = func(dst *int) bool {
					*dst = 0
					if err := c.Call(ctx, "Assets", "Read", tt.args, dst); err != nil || *dst != 42 {
						b.Errorf("reply=%d err=%v", *dst, err)
						return false
					}
					return true
				}
			)
			if !call(&reply) {
				return
			}
			b.ReportAllocs()
			if tt.parallel {
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					var reply int
					for pb.Next() {
						if !call(&reply) {
							return
						}
					}
				})
				b.StopTimer()
				return
			}
			for b.Loop() {
				if !call(&reply) {
					return
				}
			}
		})
	}
}

func benchmarkClient(b *testing.B, mode cli.FailMode, frame bool) *Client {
	b.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			msg := protocol.NewMessage()
			if err := msg.Decode(conn); err != nil {
				return
			}
			msg.SetMessageType(protocol.Response)
			msg.Payload = []byte{42}
			// The SDK server writes a complete frame. Keep the fragmented
			// WriteTo response as well for comparison with the original fixture.
			if frame {
				data := msg.EncodeSlicePointer()
				_, err = conn.Write(*data)
				protocol.PutData(data)
			} else {
				_, err = msg.WriteTo(conn)
			}
			if err != nil {
				return
			}
		}
	}()
	b.Cleanup(func() {
		ln.Close()
		<-done
	})
	builder, err := NewBuilder(b.Context(), &Options{PoolSize: 1, FailMode: mode})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { builder.Close() })
	builder.dialOpts.BackupLatency = time.Second
	c, err := builder.Build("direct://" + ln.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	return c
}
