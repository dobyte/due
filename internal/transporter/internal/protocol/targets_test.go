package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"slices"
	"strconv"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/codes"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
)

func TestTargetDecoderBoundaries(t *testing.T) {
	for _, count := range []int{0, 1, 2, 63, 64, 65, 1024, 4096, 16384, 16385, 65535} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			t.Parallel()
			var (
				d    = TargetDecoder{Borrow: true}
				want = make([]int64, count)
				raw  = make([]byte, 3+8*count+2)
				req  = buffer.NewBytes(raw)
			)
			raw[0] = byte(cluster.User)
			binary.BigEndian.PutUint16(raw[1:], uint16(count))
			for i := range count {
				want[i] = int64(i%97) - 51
				binary.BigEndian.PutUint64(raw[3+i*8:], uint64(want[i]))
			}
			raw[len(raw)-2], raw[len(raw)-1] = 1, 42
			kind, ids, disconnect, body, err := d.DecodeMulticastReq(req)
			if err != nil || kind != cluster.User || !disconnect || body != req || !bytes.Equal(body.Bytes(), []byte{42}) {
				t.Fatalf("invalid multicast decode, err=%v", err)
			}
			if ids == nil || cap(ids) != count || !slices.Equal(ids, want) || (d.block != nil) != (count > 0 && count <= 16384) {
				t.Fatal("unexpected ID storage or contents")
			}
			d.Release()
			if d.block != nil {
				t.Fatal("retained pooled storage")
			}
			req.Release()

			kind, ids, channel, err := d.DecodeSubscriptionReq(buffer.NewBytes(raw))
			if err != nil || kind != cluster.User || !slices.Equal(ids, want) || channel != "\x01*" {
				t.Fatalf("invalid subscription decode, err=%v", err)
			}
			d.Release()
		})
	}
}

func TestTargetDecoderTruncation(t *testing.T) {
	var (
		d   = TargetDecoder{Borrow: true}
		raw = []byte{byte(cluster.User), 0, 1, 0, 0, 0, 0, 0, 0, 0, 1}
	)
	for i := range len(raw) + 1 {
		req := buffer.NewBytes(raw[:i])
		if _, _, _, _, err := d.DecodeMulticastReq(req); err != errors.ErrInvalidMessage || req.Len() != i || d.block != nil {
			t.Fatalf("invalid multicast of length %d changed state", i)
		}
		if i < len(raw) {
			if _, _, _, err := d.DecodeSubscriptionReq(req); err != errors.ErrInvalidMessage || d.block != nil {
				t.Fatalf("invalid subscription of length %d borrowed IDs", i)
			}
		}
	}
}

func TestDirectResponseWireFormat(t *testing.T) {
	tests := []struct {
		frame buffer.Buffer
		want  string
	}{
		{EncodeBindReqFrame(1, 7, 42), "0000001a000200000000000000010000000000000007000000000000002a"},
		{EncodeBindResFrame(1, codes.OK), "0000000c000200000000000000010000"},
		{EncodeUnbindReqFrame(1, 42), "0000001200030000000000000001000000000000002a"},
		{EncodeUnbindResFrame(1, codes.NotFoundSession), "0000000c000300000000000000010001"},
		{EncodeGetIPReqFrame(1, cluster.User, 42), "000000130004000000000000000102000000000000002a"},
		{EncodeGetIPResFrame(1, codes.OK, "::ffff:127.0.0.1"), "000000100004000000000000000100007f000001"},
		{EncodeGetIPResFrame(1, codes.OK, "::1"), "0000001c00040000000000000001000000000000000000000000000000000001"},
		{EncodeGetIPResFrame(1, codes.NotFoundSession, "::1"), "0000000c000400000000000000010001"},
		{EncodeGetIPRes(1, codes.OK, "invalid"), "0000000c000400000000000000010000"},
		{EncodeStatReqFrame(1, cluster.User), "0000000b0005000000000000000102"},
		{EncodeStatResFrame(1, codes.OK, 42), "00000014000500000000000000010000000000000000002a"},
		{EncodeStatResFrame(1, codes.OK, 0), "0000000c000500000000000000010000"},
		{EncodeStatRes(1, codes.NotFoundSession, 42), "0000000c000500000000000000010001"},
		{EncodeIsOnlineReqFrame(1, cluster.Conn, 42), "000000130006000000000000000101000000000000002a"},
		{EncodeIsOnlineResFrame(1, codes.OK, true), "0000000d00060000000000000001000001"},
		{EncodeIsOnlineRes(1, codes.NotFoundSession, false), "0000000d00060000000000000001000100"},
		{EncodeDisconnectReqFrame(1, cluster.Conn, 7, true), "000000140007000000000000000101000000000000000701"},
		{EncodeDisconnectResFrame(1, codes.OK), "0000000c000700000000000000010000"},
		{EncodePushResFrame(1, codes.OK), "0000000c000800000000000000010000"},
		{EncodePushResFrame(1, codes.InternalError), "0000000c000800000000000000010002"},
		{EncodeMulticastResFrame(1, codes.OK), "0000000c000900000000000000010000"},
		{EncodeMulticastResFrame(1, codes.OK, 0), "0000000c000900000000000000010000"},
		{EncodeMulticastResFrame(1, codes.OK, 42), "00000014000900000000000000010000000000000000002a"},
		{EncodeMulticastResFrame(1, codes.NotFoundSession, 42), "0000000c000900000000000000010001"},
		{EncodeBroadcastResFrame(1, codes.OK, 42), "00000014000a00000000000000010000000000000000002a"},
		{EncodeBroadcastRes(1, codes.InternalError, 42), "0000000c000a00000000000000010002"},
		{EncodePublishResFrame(1, codes.OK, 0), "0000000c000b00000000000000010000"},
		{EncodePublishRes(1, codes.OK, 42), "00000014000b00000000000000010000000000000000002a"},
		{EncodeSubscribeReqFrame(1, cluster.User, []int64{42}, "r"), "00000016000c0000000000000001020001000000000000002a72"},
		{EncodeUnsubscribeReqFrame(1, cluster.User, []int64{42}, "r"), "00000016000d0000000000000001020001000000000000002a72"},
		{EncodeSubscribeResFrame(1, codes.OK), "0000000c000c00000000000000010000"},
		{EncodeUnsubscribeResFrame(1, codes.NotFoundSession), "0000000c000d00000000000000010001"},
		{EncodeTriggerReqFrame(1, cluster.Connect, 7), "00000013000e0000000000000001010000000000000007"},
		{EncodeTriggerReq(1, cluster.Connect, 7, 0), "00000013000e0000000000000001010000000000000007"},
		{EncodeTriggerReqFrame(1, cluster.Disconnect, 7, 42), "0000001b000e0000000000000001030000000000000007000000000000002a"},
		{EncodeTriggerResFrame(1, codes.InternalError), "0000000c000e00000000000000010002"},
		{EncodeGetStateReqFrame(1), "0000000a00100000000000000001"},
		{EncodeGetStateResFrame(1, codes.OK, cluster.Work), "0000000d00100000000000000001000001"},
		{EncodeSetStateReqFrame(1, cluster.Busy), "0000000b0011000000000000000102"},
		{EncodeSetStateResFrame(1, codes.OK), "0000000c001100000000000000010000"},
	}
	for _, tt := range tests {
		if got := hex.EncodeToString(tt.frame.Bytes()); got != tt.want {
			t.Errorf("frame = %s, want %s", got, tt.want)
		}
		tt.frame.Release()
	}
}

func BenchmarkBorrowedMulticastTargets(b *testing.B) {
	for _, count := range []int{64, 4096, 16384, 65535} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			var (
				d     = TargetDecoder{Borrow: true}
				frame = EncodeMulticastReq(1, cluster.User, make([]int64, count), false, buffer.NewBytes([]byte{1}))
				data  = frame.Bytes()[def.MinFrameSize:]
			)
			frame.Release()
			b.ReportAllocs()
			for b.Loop() {
				if _, ids, _, _, err := d.DecodeMulticastReq(buffer.NewBytes(data)); err != nil || len(ids) != count {
					b.Fatal(err)
				}
				d.Release()
			}
		})
	}
}
