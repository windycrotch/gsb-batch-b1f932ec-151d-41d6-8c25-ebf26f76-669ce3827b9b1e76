package windower

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/elastiflow/pipelines/datastreams"
)

// Tumbling implements fixed-size, non-overlapping, sequential windows that are
// triggered by the arrival of data. A new window is
// created only when the first element arrives after a previous window has completed.
//
// The lifecycle is as follows:
//  1. The window is idle, awaiting data.
//  2. The first element arrives, immediately starting a ticker for WindowDuration.
//  3. All subsequent elements that arrive before the ticker fires are collected into the active window.
//  4. When the ticker fires, the entire batch of collected elements is emitted (flushed).
//  5. The window returns to an idle state, waiting for the Next element to begin the cycle again.
//
// Correctness guarantees:
//   - Every Pushed element is emitted in exactly one batch (no duplicates, no
//     phantom elements), including the final batch flushed by Close.
//   - If a batch cannot be emitted because the pipeline context is canceled,
//     the affected elements are reported on the partitioner's error stream
//     (see SetErrStream) instead of being silently dropped.
//
// Visualization
//
// ---[Item 1 Arrives]---(items being collected)---[Timer Fires, Window 1 Emits]---(idle)---[Item N Arrives]---
//   |-------------------- Window 1 -------------------|                                  |---- Window 2 ----
//   <------------------ WindowDuration ---------------->

type Tumbling[T any, K comparable] struct {
	WindowDuration time.Duration
	wg             *sync.WaitGroup // WaitGroup to manage goroutines
	done           chan struct{}   // Channel to signal shutdown
	closeDone      *sync.Once      // Ensures we only close done once
	errs           *errReporter    // Optional error stream for dropped elements

	mu         sync.Mutex                 // Guards partitions and closed
	partitions []*tumblingPartition[T, K] // Partitions created so far
	closed     bool                       // Set once Close has been called
}

// NewTumbling constructs a Tumbling window partitioner.
// Parameters:
//   - windowDuration : The duration of each tumbling window.
//     This is the time after which the collected items will be flushed.
func NewTumbling[T any, K comparable](
	windowDuration time.Duration,
) *Tumbling[T, K] {
	return &Tumbling[T, K]{
		WindowDuration: windowDuration,
		wg:             &sync.WaitGroup{},
		done:           make(chan struct{}),
		closeDone:      &sync.Once{},
		errs:           &errReporter{},
	}
}

// SetErrStream implements datastreams.ErrStreamAware. The Window operator
// installs the pipeline's error stream automatically; direct users may call
// it to receive a locatable record for any elements that cannot be emitted.
func (t *Tumbling[T, K]) SetErrStream(errStream chan<- error) {
	t.errs.set(errStream)
}

// Create initializes a new partition that will collect items until the
// WindowDuration has elapsed. It returns a new partition that can be used to
// Push items into the buffer.
func (t *Tumbling[T, K]) Create(ctx context.Context, out chan<- []T) datastreams.Partition[T, K] {
	p := &tumblingPartition[T, K]{
		ctx:            ctx,
		out:            out,
		windowDuration: t.WindowDuration,
		done:           t.done,
		wg:             t.wg,
		errs:           t.errs,
	}
	t.mu.Lock()
	if t.closed {
		// The partitioner is already closed: return an inert partition whose
		// Pushes are reported instead of starting goroutines that would race
		// with the completed WaitGroup.
		p.closed = true
	} else {
		t.partitions = append(t.partitions, p)
	}
	t.mu.Unlock()
	return p
}

// Close signals the Tumbling partitioner to stop accepting new items and flush any remaining data.
// It waits for all active partitions to finish processing before returning.
// Close is idempotent: calling it more than once is safe and has no additional effect.
func (t *Tumbling[T, K]) Close() {
	t.closeDone.Do(func() {
		t.mu.Lock()
		t.closed = true
		partitions := t.partitions
		t.mu.Unlock()
		// Seal every partition before signaling shutdown. A Push that
		// completes before its partition is sealed has already registered
		// its flusher with the WaitGroup, so wg.Wait below cannot miss it.
		for _, p := range partitions {
			p.seal()
		}
		close(t.done)
	})
	t.wg.Wait()
}

type tumblingPartition[T any, K comparable] struct {
	ctx            context.Context
	out            chan<- []T
	windowDuration time.Duration
	done           chan struct{}
	wg             *sync.WaitGroup
	errs           *errReporter

	mu         sync.Mutex
	batch      []T  // Elements of the currently open window
	windowOpen bool // Whether a flusher goroutine owns the current batch
	closed     bool // Sealed by Close: no new windows may start
}

// Push adds an item to the batch. If no window is active, it starts one.
func (p *tumblingPartition[T, K]) Push(item datastreams.TimedKeyableElement[T, K]) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.errs.reportDropped("tumbling", 1, errors.New("push after partitioner close"))
		return
	}
	p.batch = append(p.batch, item.Value())
	if !p.windowOpen {
		p.windowOpen = true
		p.wg.Add(1)
		go p.waitAndFlush()
	}
	p.mu.Unlock()
}

// seal marks the partition closed so no new window (and no new goroutine or
// WaitGroup increment) can be started after the partitioner begins shutdown.
func (p *tumblingPartition[T, K]) seal() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}

// waitAndFlush owns the current window: it waits for the window to expire or
// for shutdown, then flushes the batch under the partition lock. Because the
// batch swap and the windowOpen reset happen atomically under p.mu, an
// element can never be stranded in a batch that no flusher owns.
func (p *tumblingPartition[T, K]) waitAndFlush() {
	defer p.wg.Done()
	timer := time.NewTimer(p.windowDuration)
	defer timer.Stop()

	select {
	case <-p.done:
		// Shutdown: flush whatever has been collected so the final batch
		// covers every element received before Close.
	case <-timer.C:
		// Window expired.
	}

	p.mu.Lock()
	batch := p.batch
	p.batch = nil
	p.windowOpen = false
	p.mu.Unlock()

	if len(batch) > 0 {
		p.emit(batch)
	}
}

// emit delivers a batch downstream. If the pipeline context is canceled
// before the batch can be sent, the elements are reported on the error
// stream so they remain locatable instead of silently disappearing.
func (p *tumblingPartition[T, K]) emit(batch []T) {
	select {
	case p.out <- batch:
	case <-p.ctx.Done():
		p.errs.reportDropped("tumbling", len(batch), p.ctx.Err())
	}
}

// Batch is a simple mutex-protected accumulator retained for API
// compatibility. The tumbling partition itself uses inline state guarded by
// its own mutex.
type Batch[T any] struct {
	items []T
	mu    sync.RWMutex
}

func NewBatch[T any]() *Batch[T] { return &Batch[T]{items: make([]T, 0)} }
func (s *Batch[T]) Push(item T)  { s.mu.Lock(); s.items = append(s.items, item); s.mu.Unlock() }
func (s *Batch[T]) Next() []T {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.items
	s.items = make([]T, 0)
	return b
}
