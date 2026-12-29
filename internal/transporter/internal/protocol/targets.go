package protocol

import (
	"encoding/binary"
	"math/bits"
	"sync"

	"github.com/dobyte/due/v2/cluster"
	"github.com/dobyte/due/v2/core/buffer"
	"github.com/dobyte/due/v2/errors"
	"github.com/dobyte/due/v2/internal/transporter/internal/def"
)

// Limit each pooled backing array to 128 KiB. Larger batches use exact-sized storage.
const maxTargetGrade = 14

var targetPools [maxTargetGrade + 1]sync.Pool

// TargetDecoder decodes one request. The zero value gives the caller owned
// IDs. With Borrow enabled the IDs are valid only until Release.
type TargetDecoder struct {
	Borrow bool
	block  *[]int64
}

// Release returns borrowed storage after the provider finishes reading it.
func (d *TargetDecoder) Release() {
	if d.block != nil {
		targetPools[bits.Len(uint(len(*d.block)-1))].Put(d.block)
		d.block = nil
	}
}

// DecodeSubscriptionReq decodes the shared Subscribe and Unsubscribe layout.
func (d *TargetDecoder) DecodeSubscriptionReq(buf buffer.Buffer) (cluster.Session, []int64, string, error) {
	data := buf.Bytes()
	kind, targets, offset, err := d.decodeTargets(data, 0)
	if err != nil {
		return kind, nil, "", err
	}
	return kind, targets, string(data[offset:]), nil
}

func (d *TargetDecoder) decodeTargets(data []byte, trailer int) (cluster.Session, []int64, int, error) {
	const prefix = def.B8 + def.B16
	if len(data) < prefix+trailer {
		return 0, nil, 0, errors.ErrInvalidMessage
	}
	var (
		ids    []int64
		kind   = cluster.Session(data[0])
		count  = int(binary.BigEndian.Uint16(data[def.B8:prefix]))
		offset = prefix + count*def.B64
	)
	if len(data) < offset+trailer {
		return kind, nil, 0, errors.ErrInvalidMessage
	}

	ids = d.allocate(count)
	data = data[prefix:offset]
	for i := range ids {
		ids[i] = int64(binary.BigEndian.Uint64(data))
		data = data[def.B64:]
	}
	return kind, ids, offset, nil
}

func (d *TargetDecoder) allocate(count int) []int64 {
	if !d.Borrow || count == 0 || count > 1<<maxTargetGrade {
		return make([]int64, count)
	}
	grade := bits.Len(uint(count - 1))
	d.block, _ = targetPools[grade].Get().(*[]int64)
	if d.block == nil {
		block := make([]int64, 1<<grade)
		d.block = &block
	}
	return (*d.block)[:count:count]
}
