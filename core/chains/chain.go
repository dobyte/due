package chains

import (
	"sync"
	"sync/atomic"

	"github.com/dobyte/due/v2/utils/xcall"
)

type Chain struct {
	head *node
	tail *node
	// Only the epoch may be read by a detached loop after a callback hands
	// ownership of the chain to another execution stage. The low bit marks
	// temporary cancellation. Release advances to a new even epoch.
	epoch atomic.Uint32
}

type node struct {
	prev *node
	next *node
	fn   func()
}

// nodePool recycles the link nodes allocated by a chain.
var nodePool = sync.Pool{
	New: func() any { return &node{} },
}

func NewChain() *Chain {
	return &Chain{}
}

// AddToHead adds fn to the head of the chain.
func (c *Chain) AddToHead(fn func()) {
	if c.head == nil || c.epoch.Load()&1 != 0 {
		c.releaseNodes()

		head := nodePool.Get().(*node)
		head.fn = fn
		head.prev = nil
		head.next = nil
		c.head = head
		c.tail = head
	} else {
		head := nodePool.Get().(*node)
		head.fn = fn
		head.prev = nil
		head.next = c.head
		c.head.prev = head
		c.head = head
	}
}

// AddToTail adds fn to the tail of the chain.
func (c *Chain) AddToTail(fn func()) {
	if c.tail == nil || c.epoch.Load()&1 != 0 {
		c.releaseNodes()

		tail := nodePool.Get().(*node)
		tail.fn = fn
		tail.prev = nil
		tail.next = nil
		c.tail = tail
		c.head = tail
	} else {
		tail := nodePool.Get().(*node)
		tail.fn = fn
		tail.prev = c.tail
		tail.next = nil
		c.tail.next = tail
		c.tail = tail
	}
}

// FireHead executes the chain from the head.
func (c *Chain) FireHead() {
	var (
		head  = c.head
		epoch = c.epoch.Load()
	)
	if epoch&1 != 0 {
		return
	}

	// Detach the chain first so that a callback releasing or cancelling the chain cannot recycle
	// a node that is still pending in this loop.
	c.head = nil
	c.tail = nil
	for head != nil {
		var (
			next = head.next
			fn   = head.fn
		)
		head.prev = nil
		head.next = nil
		head.fn = nil
		nodePool.Put(head)
		if c.epoch.Load() == epoch {
			xcall.Call(fn)
		}
		head = next
	}
	// Do not reset c here. A callback may have already reused it.
}

// FireTail executes the chain from the tail.
func (c *Chain) FireTail() {
	var (
		tail  = c.tail
		epoch = c.epoch.Load()
	)
	if epoch&1 != 0 {
		return
	}

	// Detach the chain first so that a callback releasing or cancelling the chain cannot recycle
	// a node that is still pending in this loop.
	c.head = nil
	c.tail = nil
	for tail != nil {
		var (
			prev = tail.prev
			fn   = tail.fn
		)
		tail.prev = nil
		tail.next = nil
		tail.fn = nil
		nodePool.Put(tail)
		if c.epoch.Load() == epoch {
			xcall.Call(fn)
		}
		tail = prev
	}
	// Do not reset c here. A callback may have already reused it.
}

// Cancel cancels execution of the chain.
func (c *Chain) Cancel() {
	c.epoch.Or(1)
}

// Recover restores the chain after it has been canceled.
func (c *Chain) Recover() {
	c.epoch.And(^uint32(1))
}

// Release releases the chain.
func (c *Chain) Release() {
	c.epoch.Store((c.epoch.Load() &^ 1) + 2)
	c.releaseNodes()
	c.head = nil
	c.tail = nil
}

// releaseNodes returns every link node to the pool without touching the chain state.
func (c *Chain) releaseNodes() {
	for head := c.head; head != nil; {
		next := head.next
		head.prev = nil
		head.next = nil
		head.fn = nil
		nodePool.Put(head)
		head = next
	}
}
