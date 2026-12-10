package windower

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/elastiflow/pipelines/datastreams"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pushElements pushes count elements with the given spacing into the partition.
func pushElements(p datastreams.Partition[int, string], start, count int, spacing time.Duration) {
	for i := start; i < start+count; i++ {
		p.Push(newTestElement(i))
		if spacing > 0 {
			time.Sleep(spacing)
		}
	}
}

// collectWindows drains out until it is closed and returns all batches.
func collectWindows(out <-chan []int) [][]int {
	var results [][]int
	for w := range out {
		results = append(results, w)
	}
	return results
}

// assertExactlyOnce asserts that the multiset of elements across all batches
// is exactly want (each element appearing exactly once, no more, no less).
func assertExactlyOnce(t *testing.T, batches [][]int, want []int) {
	t.Helper()
	seen := make(map[int]int, len(want))
	for _, b := range batches {
		for _, v := range b {
			seen[v]++
		}
	}
	for _, v := range want {
		assert.Equal(t, 1, seen[v], "element %d must appear in exactly one batch", v)
	}
	assert.Len(t, seen, len(want), "no phantom elements may appear")
}

// TestTumblingExactlyOnceOnClose verifies that after the upstream closes
// normally, every received element is covered by exactly one window batch.
func TestTumblingExactlyOnceOnClose(t *testing.T) {
	t.Parallel()
	const count = 50
	partitioner := NewTumbling[int, string](60 * time.Millisecond)
	out := make(chan []int, count)
	go func() {
		defer close(out)
		p := partitioner.Create(context.Background(), out)
		pushElements(p, 1, count, 10*time.Millisecond)
		partitioner.Close()
	}()

	batches := collectWindows(out)
	want := make([]int, 0, count)
	for i := 1; i <= count; i++ {
		want = append(want, i)
	}
	assertExactlyOnce(t, batches, want)
}

// TestTumblingConcurrentPushFlush hammers Push from several goroutines while
// windows flip, then closes. No element may be lost (the historical orphan
// bug stranded elements pushed between a flush and the window reset) or
// duplicated.
func TestTumblingConcurrentPushFlush(t *testing.T) {
	t.Parallel()
	const workers = 4
	const perWorker = 40
	partitioner := NewTumbling[int, string](2 * time.Millisecond)
	out := make(chan []int, workers*perWorker)
	go func() {
		defer close(out)
		p := partitioner.Create(context.Background(), out)
		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(base int) {
				defer wg.Done()
				pushElements(p, base, perWorker, 0)
			}(w*perWorker + 1)
		}
		wg.Wait()
		partitioner.Close()
	}()

	batches := collectWindows(out)
	want := make([]int, 0, workers*perWorker)
	for i := 1; i <= workers*perWorker; i++ {
		want = append(want, i)
	}
	assertExactlyOnce(t, batches, want)
}

// TestTumblingFinalFlushOnClose verifies that elements still inside an open
// window when Close is called are emitted in a final batch.
func TestTumblingFinalFlushOnClose(t *testing.T) {
	t.Parallel()
	partitioner := NewTumbling[int, string](time.Hour) // window never expires on its own
	out := make(chan []int, 1)
	go func() {
		defer close(out)
		p := partitioner.Create(context.Background(), out)
		pushElements(p, 1, 5, 0)
		partitioner.Close()
	}()

	batches := collectWindows(out)
	require.Len(t, batches, 1, "the open window must be flushed on Close")
	assert.ElementsMatch(t, []int{1, 2, 3, 4, 5}, batches[0])
}

// TestTumblingCancelReportsDropped verifies that when the pipeline context is
// canceled before the final batch can be delivered, the stranded elements
// leave a locatable record on the error stream instead of vanishing, and
// shutdown completes promptly.
func TestTumblingCancelReportsDropped(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	partitioner := NewTumbling[int, string](time.Hour)
	partitioner.SetErrStream(errs)
	out := make(chan []int) // unbuffered and undrained: emit can never succeed

	p := partitioner.Create(ctx, out)
	pushElements(p, 1, 5, 0)

	cancel()
	done := make(chan struct{})
	go func() {
		partitioner.Close()
		close(done)
	}()

	select {
	case err := <-errs:
		assert.True(t, datastreams.IsWindowError(err), "expected a WINDOW error, got: %v", err)
		assert.Contains(t, err.Error(), "5 element(s)")
	case <-time.After(2 * time.Second):
		t.Fatal("expected a dropped-elements record on the error stream")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not complete within 2s of cancellation")
	}
}

// TestTumblingCloseIdempotent verifies that repeated Close calls are safe:
// no panic, no duplicate delivery, no duplicate error records.
func TestTumblingCloseIdempotent(t *testing.T) {
	t.Parallel()
	partitioner := NewTumbling[int, string](time.Hour)
	out := make(chan []int, 1)
	go func() {
		defer close(out)
		p := partitioner.Create(context.Background(), out)
		pushElements(p, 1, 3, 0)
		partitioner.Close()
		partitioner.Close()
		partitioner.Close()
	}()

	batches := collectWindows(out)
	assertExactlyOnce(t, batches, []int{1, 2, 3})
}

// TestTumblingPushAfterClose verifies that a Push racing with/after Close
// does not panic and leaves a locatable record instead of being silently
// accepted into a window that will never flush.
func TestTumblingPushAfterClose(t *testing.T) {
	t.Parallel()
	errs := make(chan error, 1)
	partitioner := NewTumbling[int, string](time.Hour)
	partitioner.SetErrStream(errs)
	out := make(chan []int, 1)
	p := partitioner.Create(context.Background(), out)
	partitioner.Close()

	p.Push(newTestElement(42))
	select {
	case err := <-errs:
		assert.True(t, datastreams.IsWindowError(err), "expected a WINDOW error, got: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("push after Close must leave a record on the error stream")
	}
}

// TestSlidingCancelReportsDropped verifies the sliding partitioner also
// accounts for elements that cannot be emitted after cancellation.
func TestSlidingCancelReportsDropped(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	partitioner := NewSliding[int, string](time.Hour, time.Hour)
	partitioner.SetErrStream(errs)
	out := make(chan []int) // unbuffered and undrained

	p := partitioner.Create(ctx, out)
	pushElements(p, 1, 4, 0)

	cancel()
	done := make(chan struct{})
	go func() {
		partitioner.Close()
		close(done)
	}()

	select {
	case err := <-errs:
		assert.True(t, datastreams.IsWindowError(err), "expected a WINDOW error, got: %v", err)
		assert.Contains(t, err.Error(), "4 element(s)")
	case <-time.After(2 * time.Second):
		t.Fatal("expected a dropped-elements record on the error stream")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not complete within 2s of cancellation")
	}
}

// TestSlidingCloseIdempotent verifies repeated Close calls are safe.
func TestSlidingCloseIdempotent(t *testing.T) {
	t.Parallel()
	partitioner := NewSliding[int, string](time.Hour, time.Hour)
	out := make(chan []int, 1)
	go func() {
		defer close(out)
		p := partitioner.Create(context.Background(), out)
		pushElements(p, 1, 3, 0)
		partitioner.Close()
		partitioner.Close()
	}()

	batches := collectWindows(out)
	assertExactlyOnce(t, batches, []int{1, 2, 3})
}

// TestPartitionerCreateAfterClose verifies that creating a partition after
// the partitioner was closed does not start goroutines or panic, and that
// pushes into it are reported rather than silently lost.
func TestPartitionerCreateAfterClose(t *testing.T) {
	t.Parallel()
	for name, newPartitioner := range map[string]func(errs chan<- error) datastreams.Partitioner[int, string]{
		"tumbling": func(errs chan<- error) datastreams.Partitioner[int, string] {
			w := NewTumbling[int, string](time.Hour)
			w.SetErrStream(errs)
			return w
		},
		"sliding": func(errs chan<- error) datastreams.Partitioner[int, string] {
			w := NewSliding[int, string](time.Hour, time.Hour)
			w.SetErrStream(errs)
			return w
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			errs := make(chan error, 1)
			partitioner := newPartitioner(errs)
			partitioner.Close()
			out := make(chan []int, 1)
			p := partitioner.Create(context.Background(), out)
			require.NotNil(t, p)
			p.Push(newTestElement(7))
			select {
			case err := <-errs:
				assert.True(t, datastreams.IsWindowError(err), "expected a WINDOW error, got: %v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("push into a closed partitioner must leave a record on the error stream")
			}
			// Close again: must remain a no-op.
			partitioner.Close()
		})
	}
}

// TestTumblingGoroutinesReleased verifies goroutines return to baseline after
// the partitioner shuts down. Not parallel: it asserts on the process-wide
// goroutine count.
func TestTumblingGoroutinesReleased(t *testing.T) {
	before := numGoroutines()
	partitioner := NewTumbling[int, string](5 * time.Millisecond)
	out := make(chan []int, 100)
	done := make(chan struct{})
	go func() {
		defer close(out)
		defer close(done)
		p := partitioner.Create(context.Background(), out)
		pushElements(p, 1, 30, 2*time.Millisecond)
		partitioner.Close()
	}()
	_ = collectWindows(out)
	<-done
	waitForGoroutines(t, before)
}

func TestSlidingGoroutinesReleased(t *testing.T) {
	before := numGoroutines()
	partitioner := NewSliding[int, string](20*time.Millisecond, 5*time.Millisecond)
	out := make(chan []int, 100)
	done := make(chan struct{})
	go func() {
		defer close(out)
		defer close(done)
		p := partitioner.Create(context.Background(), out)
		pushElements(p, 1, 30, 2*time.Millisecond)
		partitioner.Close()
	}()
	_ = collectWindows(out)
	<-done
	waitForGoroutines(t, before)
}
