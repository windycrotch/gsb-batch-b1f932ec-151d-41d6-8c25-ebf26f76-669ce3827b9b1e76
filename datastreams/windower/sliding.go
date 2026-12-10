package windower

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/elastiflow/pipelines/datastreams"
)

var slidingBatchPool = sync.Pool{
	New: func() interface{} {
		return &SlidingBatch[any]{
			items: make([]record[any], 0),
		}
	},
}

// record pairs a value with the moment it arrived.
type record[T any] struct {
	val T
	ts  time.Time
}

type SlidingBatch[T any] struct {
	items []record[T]
	// covered is the number of leading items that have been emitted at least
	// once. Items at indexes >= covered have been Pushed since the last
	// emission and must be included in the next emitted window no matter
	// what their timestamps say — wall-clock granularity and timer lateness
	// must never silently drop them.
	covered int
	mu      sync.RWMutex
}

// NewSlidingBatch constructs a new Sliding batch.
func NewSlidingBatch[T any]() *SlidingBatch[T] {
	return &SlidingBatch[T]{
		items: make([]record[T], 0),
	}
}

// Push appends the item with its arrival timestamp.
func (s *SlidingBatch[T]) Push(item T, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = append(s.items, record[T]{val: item, ts: now})
}

// Next returns the current window and evicts expired records.
//
// The window contains every record with a timestamp in the half-open
// interval (now-windowDuration, now], plus any record that has never been
// emitted (see covered). Records at or before now-windowDuration can no
// longer appear in a future window and are evicted — but only after any
// not-yet-emitted records among them have been included in this window.
//
// Because emission coverage is tracked by position rather than inferred
// from timestamps, adjacent non-overlapping windows (SlideInterval ==
// WindowDuration) emit every record exactly once, and timer drift cannot
// open a gap that silently drops records.
func (s *SlidingBatch[T]) Next(
	windowDuration time.Duration,
	now time.Time,
) []T {
	s.mu.Lock()
	defer s.mu.Unlock()

	threshold := now.Add(-windowDuration)

	tsCut := sort.Search(len(s.items), func(i int) bool {
		return s.items[i].ts.After(threshold)
	})
	emitCut := tsCut
	if s.covered < emitCut {
		emitCut = s.covered
	}

	var w []T
	if emitCut < len(s.items) {
		w = make([]T, len(s.items)-emitCut)
		for i, rec := range s.items[emitCut:] {
			w[i] = rec.val
		}
	}

	if tsCut > 0 {
		tail := s.items[tsCut:]
		newBuf := make([]record[T], len(tail))
		copy(newBuf, tail)
		s.items = newBuf
	}
	// Every record still held has been emitted by this window.
	s.covered = len(s.items)

	return w
}

// DrainUncovered removes and returns every record that has not been emitted
// by any previous window, leaving the batch empty. It is used for the final
// flush on shutdown: already-emitted records are discarded instead of being
// delivered twice, and not-yet-emitted records are covered exactly once.
func (s *SlidingBatch[T]) DrainUncovered() []T {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.covered >= len(s.items) {
		s.items = nil
		s.covered = 0
		return nil
	}
	tail := s.items[s.covered:]
	w := make([]T, len(tail))
	for i, rec := range tail {
		w[i] = rec.val
	}
	s.items = nil
	s.covered = 0
	return w
}

func (s *SlidingBatch[T]) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.items == nil {
		return 0
	}
	return len(s.items)
}

func (s *SlidingBatch[T]) release() {
	s.items = s.items[:0]
	s.covered = 0
	slidingBatchPool.Put(s)
}

// Sliding implements time-based, overlapping windows of a fixed duration.
//
//
// The relationship between WindowDuration and SlideInterval determines the behavior:
//
//  ** (SlideInterval < WindowDuration): ** This is the classic
//     sliding window where elements can belong to multiple windows.
//
//     Time ->
//     |------- Window 1 -------|
//         |------- Window 2 -------|
//             |------- Window 3 -------|
//     <--SI-->
//     <---------- WindowDuration ---------->
//
// ** (SlideInterval == WindowDuration):** The windows are adjacent
//     and do not overlap. This configuration behaves exactly an windowInterval window.
//
//     |-- Window 1 --|-- Window 2 --|-- Window 3 --|
//
// ** (SlideInterval > WindowDuration): ** Some elements will be
//     dropped as they fall in the gaps between the end of one window and the start of the Next.
//
//     |-- Win 1 --|   (gap)   |-- Win 2 --|
//

type Sliding[T any, K comparable] struct {
	WindowDuration time.Duration
	SlideInterval  time.Duration // This defines the cadence
	wg             *sync.WaitGroup
	done           chan struct{} // Used to signal shutdown
	closeDone      *sync.Once    // Ensures we only close done once
	errs           *errReporter  // Optional error stream for dropped elements

	mu     sync.Mutex // Guards closed
	closed bool       // Set once Close has been called
}

// NewSliding constructs a Sliding partitioner.
// Parameters:
//   - windowDuration : The duration of each tumbling window.
//     This is the time after which the collected items will be flushed.
//   - slideInterval  : The windowInterval at which the window is slid forward.
//     This determines how often the window is evaluated and flushed.
func NewSliding[T any, K comparable](
	windowDuration, slideInterval time.Duration,
) *Sliding[T, K] {
	if windowDuration <= 0 {
		windowDuration = 1 * time.Nanosecond // default to 1 Nanosecond
	}
	if slideInterval <= 0 {
		slideInterval = 1 * time.Nanosecond // default to 1 Nanosecond
	}

	return &Sliding[T, K]{
		WindowDuration: windowDuration,
		SlideInterval:  slideInterval,
		wg:             &sync.WaitGroup{},
		done:           make(chan struct{}),
		closeDone:      &sync.Once{},
		errs:           &errReporter{},
	}
}

// SetErrStream implements datastreams.ErrStreamAware. The Window operator
// installs the pipeline's error stream automatically; direct users may call
// it to receive a locatable record for any elements that cannot be emitted.
func (s *Sliding[T, K]) SetErrStream(errStream chan<- error) {
	s.errs.set(errStream)
}

// Create initializes a new partition that will publish items
// every `s.SlideInterval` duration, flushing the items collected in the
// last `s.WindowDuration` duration. It returns a new partition
// that can be used to Push items into the buffer.
func (s *Sliding[T, K]) Create(ctx context.Context, out chan<- []T) datastreams.Partition[T, K] {
	p := &slidingPartition[T, K]{
		ctx:            ctx,
		out:            out,
		WindowDuration: s.WindowDuration,
		batch:          NewSlidingBatch[T](),
		timer:          time.NewTimer(s.SlideInterval),
		interval:       s.SlideInterval,
		wg:             s.wg,
		done:           s.done,
		errs:           s.errs,
	}

	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		// The partitioner is already closed: stop the timer and return an
		// inert partition instead of starting a goroutine that would race
		// with the completed WaitGroup.
		p.timer.Stop()
		p.closed = true
		return p
	}

	p.wg.Add(1)
	go p.run()
	return p
}

// Close signals the Sliding partitioner to stop, flushing any elements that
// have not been covered by a previously emitted window. Close is idempotent:
// calling it more than once is safe and has no additional effect.
func (s *Sliding[T, K]) Close() {
	s.closeDone.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		close(s.done)
	})
	s.wg.Wait()
}

type slidingPartition[T any, K comparable] struct {
	ctx            context.Context
	WindowDuration time.Duration
	out            chan<- []T
	batch          *SlidingBatch[T]
	timer          *time.Timer
	interval       time.Duration // SlideInterval defines the cadence at which the window is slid forward
	wg             *sync.WaitGroup
	done           chan struct{} // Used to signal shutdown
	errs           *errReporter
	closed         bool // Partitioner was already closed at Create time
}

func (p *slidingPartition[T, K]) Push(item datastreams.TimedKeyableElement[T, K]) {
	if p.closed {
		p.errs.reportDropped("sliding", 1, errors.New("push after partitioner close"))
		return
	}
	p.batch.Push(item.Value(), item.Time())
}

func (p *slidingPartition[T, K]) Close() {
	p.batch.release()
}

// emit delivers a window downstream. If the pipeline context is canceled
// before the window can be sent, the elements are reported on the error
// stream so they remain locatable instead of silently disappearing.
func (p *slidingPartition[T, K]) emit(window []T) {
	select {
	case p.out <- window:
	case <-p.ctx.Done():
		p.errs.reportDropped("sliding", len(window), p.ctx.Err())
	}
}

func (p *slidingPartition[T, K]) run() {
	defer p.wg.Done()
	for {
		select {
		case now := <-p.timer.C:
			if window := p.batch.Next(p.WindowDuration, now); len(window) > 0 {
				p.emit(window)
			}
			p.timer.Reset(p.interval)
		case <-p.done:
			p.timer.Stop()
			// Final flush on shutdown: emit only elements not covered by any
			// previously emitted window, so shutdown never re-delivers data.
			if window := p.batch.DrainUncovered(); len(window) > 0 {
				p.emit(window)
			}
			return
		}
	}
}

// Interval is a convenience constructor for a sliding window
// It continuously partitions data into sequential, non-overlapping windows of a fixed 'Interval'.
//
//
// It's ideal for periodic, regular reporting, such as "calculate the total
// number of events every 5 minutes".
//
//
//
// Visualization
//
// |---- Window 1 ----|---- Window 2 ----|---- Window 3 ----|
//

// NewInterval is a convenience constructor for a sliding window
// where the SlideInterval equals the WindowDuration.
func NewInterval[T any, K comparable](
	interval time.Duration,
) *Sliding[T, K] {
	return NewSliding[T, K](interval, interval)
}
