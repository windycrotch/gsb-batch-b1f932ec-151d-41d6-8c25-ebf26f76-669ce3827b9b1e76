package queue

import (
	"sync"
)

// CondQueue is a single-consumer blocking queue built on top of RWQueue.
//
// The previous implementation paired sync.Cond with a no-op Locker and used a
// separate atomic waiter counter to decide whether to signal. A producer could
// run between the consumer's empty-check and its Cond.Wait registration, which
// made the wakeup (notably the nil close marker) get lost and left the writer
// goroutine blocked forever while the connection was being torn down.
//
// The condition variable is now protected by a real mutex and the queued-item
// counter is updated under that same mutex, so the wait/push handshake is
// race-free and every Push (including the nil shutdown marker) wakes a waiter.
type CondQueue struct {
	rwQueue *RWQueue

	mu    sync.Mutex
	cond  *sync.Cond
	count int
}

func NewCondQueue() *CondQueue {
	q := &CondQueue{
		rwQueue: NewRWQueue(),
	}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (c *CondQueue) Push(msg interface{}) {
	c.rwQueue.Push(msg)

	c.mu.Lock()
	c.count++
	c.cond.Signal()
	c.mu.Unlock()
}

// Get blocks until at least one item is available and then drains up to count
// items into list. The returned number of items may be smaller than count.
func (c *CondQueue) Get(list []interface{}, count uint32) uint32 {
	c.mu.Lock()
	for c.count <= 0 {
		c.cond.Wait()
	}
	c.mu.Unlock()

	readCount, _ := c.rwQueue.Get(list, count)

	c.mu.Lock()
	c.count -= int(readCount)
	if c.count < 0 {
		c.count = 0
	}
	c.mu.Unlock()

	return readCount
}

// Len returns the number of pushed items not yet drained. It is a best-effort
// snapshot intended for diagnostics.
func (c *CondQueue) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}
