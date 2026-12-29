package gate

import (
	"context"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
)

type delayedMulticastProvider struct {
	Provider

	targets []int64
	body    buffer.Buffer
}

func (p *delayedMulticastProvider) Multicast(_ context.Context, _ cluster.Session, targets []int64, _ bool, body buffer.Buffer) (int64, error) {
	p.targets = targets
	p.body = body
	return int64(len(targets)), nil
}

func TestServerTargetOwnership(t *testing.T) {
	var (
		provider = &delayedMulticastProvider{}
		opts     = &ServerOptions{Addr: "127.0.0.1:0"}
		req      = buffer.NewBytesWithCapacity(4 + 4096*8 + 1)
		data     = req.Bytes()
	)
	s, err := NewServer(provider, opts)
	if err != nil || s.borrowTargets {
		t.Fatalf("expected owned targets by default, err=%v", err)
	}
	data[0] = byte(cluster.User)
	binary.BigEndian.PutUint16(data[1:], 4096)
	binary.BigEndian.PutUint64(data[3:], 42)
	data[len(data)-1] = 123
	if err = s.multicast(nil, 0, req); err != nil {
		t.Fatal(err)
	}
	defer provider.body.Release()
	clear(data)
	if req.Len() != 0 || provider.body.(*buffer.Bytes).Cap() != 1 || !slices.Equal(provider.body.Bytes(), []byte{123}) || provider.targets[0] != 42 {
		t.Fatal("delayed provider should retain independent IDs and compact message")
	}
	s, err = NewServerWithBorrowedTargets(provider, opts)
	if err != nil || !s.borrowTargets {
		t.Fatalf("expected borrowed targets, err=%v", err)
	}
	req = buffer.NewBytes([]byte{byte(cluster.User), 0, 1})
	if err = s.multicast(nil, 0, req); err != errors.ErrInvalidMessage || req.Len() != 0 {
		t.Fatalf("invalid frame not rejected and released: %v", err)
	}
}

func TestCompactMulticastBodyThresholds(t *testing.T) {
	tests := []struct {
		capacity int
		size     int
		compact  bool
	}{
		{32767, 64, false},
		{32768, 0, false},
		{32768, 4096, true},
		{32768, 4097, false},
	}
	for _, tt := range tests {
		var (
			frame = buffer.NewBytesWithCapacity(tt.capacity)
			moved = frame.Slide(tt.capacity - tt.size)
			body  = compactMulticastBody(frame)
		)
		if !moved || (body != frame) != tt.compact || body.Len() != tt.size {
			t.Errorf("capacity=%d size=%d, got capacity=%d length=%d", tt.capacity, tt.size, body.Cap(), body.Len())
		}
		body.Release()
	}
}
