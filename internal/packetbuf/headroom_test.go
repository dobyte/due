package packetbuf

import (
	"testing"

	"github.com/dobyte/due/v2/packet"
)

type customPacker struct{ packet.Packer }

func (customPacker) MessageBufferHeadroom() int { return 16 }

func TestDeliverHeadroom(t *testing.T) {
	var (
		header = packet.MessageBufferHeadroom()
		extra  = packet.ReadBufferHeadroom()
		limit  = 128 - header
	)
	for _, tc := range []struct{ size, want int }{
		{limit - extra, header + extra},
		{limit - extra + 1, header},
		{limit, header},
		{limit + 1, header + extra},
	} {
		if got := DeliverHeadroom(tc.size); got != tc.want {
			t.Errorf("size %d: headroom=%d, want %d", tc.size, got, tc.want)
		}
	}
	defer packet.SetPacker(packet.GetPacker())
	packet.SetPacker(customPacker{packet.GetPacker()})
	if got := DeliverHeadroom(1024); got != 16 {
		t.Errorf("custom packer headroom=%d", got)
	}
}
