package buffer

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

type countingOrder struct {
	binary.ByteOrder
	calls int
}

func (o *countingOrder) PutUint64(buf []byte, v uint64) {
	o.calls++
	o.ByteOrder.PutUint64(buf, v)
}

func TestWriteInt64sBatch(t *testing.T) {
	for _, n := range []int{0, 1, 2, 3, 64, 4096, 65535} {
		var (
			custom = &countingOrder{ByteOrder: binary.BigEndian}
			values = make([]int64, n)
		)
		for i := range values {
			values[i] = []int64{math.MinInt64, math.MaxInt64, -1, 0, int64(i)}[i%5]
		}
		for _, order := range []binary.ByteOrder{binary.BigEndian, binary.LittleEndian, custom} {
			var (
				w    = NewWriterWithCapacity(3)
				want = make([]byte, 1+n*8+1)
			)
			w.WriteUint8s(10)
			w.WriteInt64s(order, values...)
			w.WriteUint8s(20)
			want[0], want[len(want)-1] = 10, 20
			for i, v := range values {
				if order == binary.LittleEndian {
					binary.LittleEndian.PutUint64(want[1+8*i:], uint64(v))
				} else {
					binary.BigEndian.PutUint64(want[1+8*i:], uint64(v))
				}
			}
			if !bytes.Equal(w.Bytes(), want) {
				t.Fatalf("order %s, count %d: wrong bytes or write position", order, n)
			}
		}
		if custom.calls != n {
			t.Fatalf("custom order called %d times, want %d", custom.calls, n)
		}
	}
}
