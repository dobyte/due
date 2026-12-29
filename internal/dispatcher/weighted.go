package dispatcher

import (
	"math"
	"math/big"
	"sync"
)

// Limit each precomputed table to 8 KiB on 64-bit systems.
const maxWRPeriod = 1024

// wrSchedule contains only immutable data. Each route advances its own counter.
type wrSchedule struct {
	seq        []*serviceEndpoint
	total      int64
	pairWeight uint64 // First endpoint's normalized weight for direct two-way picks.
}

type smoothWR struct {
	wrSchedule
	mu      sync.Mutex
	weights []smoothWeight
	wide    *wideWR
}

// sharedWR belongs to one group of routes with identical ordered endpoints
// in one snapshot. Online pickers keep all mutable weights local to a route.
type sharedWR struct {
	once     sync.Once
	schedule wrSchedule
}

func (s *sharedWR) picker(eps []*serviceEndpoint) *smoothWR {
	if s == nil {
		return newSmoothWR(eps)
	}
	var first *smoothWR
	s.once.Do(func() {
		first = newSmoothWR(eps)
		s.schedule = first.wrSchedule
	})
	if first != nil {
		return first
	}
	if len(s.schedule.seq) != 0 || s.schedule.pairWeight != 0 {
		return &smoothWR{wrSchedule: s.schedule}
	}
	return newSmoothWR(eps)
}

type smoothWeight struct {
	weight  int64
	current int64
}

// newSmoothWR preserves first-in-snapshot tie breaking for both cached and online picks.
func newSmoothWR(eps []*serviceEndpoint) *smoothWR {
	var (
		divisor int
		total   int64
		limit   = int64(math.MaxInt64) / int64(len(eps))
		low     = max(1, eps[0].weight)
		high    = low
		picker  = &smoothWR{}
	)
	for _, ep := range eps {
		w := max(1, ep.weight)
		low = min(low, w)
		high = max(high, w)
		divisor = gcd(divisor, w)
	}
	if low == high {
		picker.seq = eps
		return picker
	}

	// After a pick the currents sum to zero and each is >= -total.
	// The next addition is therefore bounded by len(eps)*total.
	for _, ep := range eps {
		w := int64(max(1, ep.weight) / divisor)
		if w > limit-total {
			picker.wide = newWideWR(eps, divisor)
			return picker
		}
		total += w
	}
	picker.total = total
	if total > maxWRPeriod {
		// Cap the product of the position and the first weight at 64 bits.
		if len(eps) == 2 && total <= math.MaxUint32 {
			picker.pairWeight = uint64(max(1, eps[0].weight) / divisor)
			return picker
		}
		if high-low == divisor && len(eps) <= maxWRPeriod {
			picker.seq = adjacentWRRound(eps, high)
			return picker
		}
	}
	picker.weights = make([]smoothWeight, len(eps))
	for i, ep := range eps {
		picker.weights[i].weight = int64(max(1, ep.weight) / divisor)
	}
	if total <= maxWRPeriod {
		picker.seq = make([]*serviceEndpoint, total)
		for i := range picker.seq {
			picker.seq[i] = eps[picker.next()]
		}
		picker.weights = nil
	}
	return picker
}

// For normalized weights k and k+1, the score before pick t equals
// t*weight - previousPicks*total. For 0 < t < total a one-pick lead
// outweighs the entire weight difference. Thus each round visits the
// heavier endpoints first, then the lighter ones, in stable order.
// After k complete rounds only the heavier prefix remains in this period.
func adjacentWRRound(eps []*serviceEndpoint, high int) []*serviceEndpoint {
	order := make([]*serviceEndpoint, 0, len(eps))
	for _, ep := range eps {
		if ep.weight == high {
			order = append(order, ep)
		}
	}
	for _, ep := range eps {
		if ep.weight != high {
			order = append(order, ep)
		}
	}
	return order
}

// next advances the picker during initialization or under the route's picker lock.
func (p *smoothWR) next() int {
	if p.wide != nil {
		return p.wide.next()
	}
	var (
		best  int
		score = int64(math.MinInt64)
	)
	for i := range p.weights {
		w := &p.weights[i]
		w.current += w.weight
		if w.current > score {
			best = i
			score = w.current
		}
	}
	p.weights[best].current = score - p.total
	return best
}

// wideWR handles weights whose normalized sum or intermediate currents may overflow int64.
type wideWR struct {
	weights []big.Int
	current []big.Int
	total   big.Int
}

func newWideWR(eps []*serviceEndpoint, divisor int) *wideWR {
	p := &wideWR{weights: make([]big.Int, len(eps)), current: make([]big.Int, len(eps))}
	for i, ep := range eps {
		p.weights[i].SetInt64(int64(max(1, ep.weight) / divisor))
		p.total.Add(&p.total, &p.weights[i])
	}
	return p
}

func (p *wideWR) next() int {
	best := 0
	for i := range p.current {
		w := &p.current[i]
		w.Add(w, &p.weights[i])
		if w.Cmp(&p.current[best]) > 0 {
			best = i
		}
	}
	p.current[best].Sub(&p.current[best], &p.total)
	return best
}
