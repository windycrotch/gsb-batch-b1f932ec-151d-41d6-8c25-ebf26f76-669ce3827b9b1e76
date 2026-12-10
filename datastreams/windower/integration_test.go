package windower_test

import (
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/elastiflow/pipelines"
	"github.com/elastiflow/pipelines/datastreams"
	"github.com/elastiflow/pipelines/datastreams/sources"
	"github.com/elastiflow/pipelines/datastreams/windower"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// windowPipeline builds a single-key tumbling-window pipeline over an input
// channel and returns the pieces a test needs to drive it.
func windowPipeline(
	ctx context.Context,
	in <-chan int,
	errCh chan error,
	fanOut int,
	windowDur time.Duration,
) (*pipelines.Pipeline[int, []int], <-chan []int) {
	pl := pipelines.New[int, []int](ctx, sources.FromChannel(in), errCh)
	out := pl.Stream(func(ds datastreams.DataStream[int]) datastreams.DataStream[[]int] {
		if fanOut > 1 {
			ds = ds.FanOut(datastreams.Params{Num: fanOut})
		}
		keyed := datastreams.KeyBy[int, string](ds, func(v int) string { return "single-key" })
		return datastreams.Window[int, string, []int](
			keyed,
			func(win []int) ([]int, error) { return win, nil },
			windower.NewTumbling[int, string](windowDur),
			datastreams.Params{SegmentName: "integration-window"},
		)
	})
	return pl, out.Out()
}

// countElements flattens batches into per-element occurrence counts.
func countElements(batches [][]int) map[int]int {
	seen := make(map[int]int)
	for _, b := range batches {
		for _, v := range b {
			seen[v]++
		}
	}
	return seen
}

// TestWindowFanOutSameKeyExactlyOnce drives one key through a fanned-out
// (multi-stream) pipeline so several dispatch goroutines race to create the
// key's partition. The key must still resolve to a single partition: after a
// normal upstream close, every element is covered by exactly one batch.
func TestWindowFanOutSameKeyExactlyOnce(t *testing.T) {
	t.Parallel()
	const count = 400
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 16)
	defer close(errCh)
	in := make(chan int)

	pl, out := windowPipeline(ctx, in, errCh, 4, 40*time.Millisecond)
	defer pl.Close()

	go func() {
		defer close(in)
		for i := 1; i <= count; i++ {
			in <- i
		}
	}()

	var batches [][]int
	for b := range out {
		batches = append(batches, b)
	}

	seen := countElements(batches)
	for i := 1; i <= count; i++ {
		assert.Equal(t, 1, seen[i], "element %d must appear in exactly one batch", i)
	}
	assert.Len(t, seen, count, "no phantom elements may appear")
	assert.Empty(t, errCh, "no elements may be reported dropped on a clean run")
}

// TestWindowCancelShutdown verifies the shutdown contract: after cancellation
// the pipeline stops accepting new elements and finishes within 2 seconds,
// emitted batches contain no duplicates, repeated Close calls are a no-op,
// and goroutines return to their pre-pipeline level.
//
// Not parallel: it asserts on the process-wide goroutine count.
func TestWindowCancelShutdown(t *testing.T) {
	before := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 64)
	in := make(chan int)

	// Collect error records without the test ever blocking the pipeline.
	var mu sync.Mutex
	var records []error
	drainerDone := make(chan struct{})
	go func() {
		defer close(drainerDone)
		for err := range errCh {
			mu.Lock()
			records = append(records, err)
			mu.Unlock()
		}
	}()

	pl, out := windowPipeline(ctx, in, errCh, 1, 30*time.Millisecond)

	// Producer: keeps offering elements until the context stops it.
	go func() {
		defer close(in)
		for i := 1; ; i++ {
			select {
			case in <- i:
			case <-ctx.Done():
				return
			}
		}
	}()

	time.Sleep(300 * time.Millisecond)
	cancel()

	// The output must close promptly after cancellation.
	var batches [][]int
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for b := range out {
			batches = append(batches, b)
		}
	}()
	select {
	case <-drained:
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline did not finish shutdown within 2s of cancellation")
	}

	// Shutdown is idempotent: repeated Close must not panic or re-deliver.
	pl.Close()
	pl.Close()

	// Wait covers the window closer and partitioner flushers, so after it
	// returns no goroutine can still send to the error stream.
	waitDone := make(chan struct{})
	go func() {
		pl.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline Wait did not return within 2s of cancellation")
	}

	// Whatever was emitted must not contain duplicates.
	seen := countElements(batches)
	for v, n := range seen {
		assert.Equal(t, 1, n, "element %d was delivered %d times", v, n)
	}

	// Goroutines settle back to the pre-pipeline level.
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	assert.LessOrEqual(t, runtime.NumGoroutine(), before+2,
		"goroutines did not settle: before=%d after=%d", before, runtime.NumGoroutine())

	// All pipeline goroutines have settled, so no more error records can be
	// produced; it is now safe to close the error channel.
	close(errCh)
	<-drainerDone
	mu.Lock()
	defer mu.Unlock()
	for _, err := range records {
		assert.True(t, datastreams.IsWindowError(err), "unexpected non-window error: %v", err)
	}
}

// TestWindowBackpressureNoLoss slows the consumer down and verifies the
// pipeline applies backpressure (blocks) instead of dropping elements: every
// element still arrives exactly once and nothing is reported dropped.
func TestWindowBackpressureNoLoss(t *testing.T) {
	t.Parallel()
	const count = 200
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 16)
	in := make(chan int)

	pl, out := windowPipeline(ctx, in, errCh, 1, 20*time.Millisecond)
	defer pl.Close()

	go func() {
		defer close(in)
		for i := 1; i <= count; i++ {
			in <- i
		}
	}()

	var batches [][]int
	for b := range out {
		batches = append(batches, b)
		time.Sleep(5 * time.Millisecond) // slow consumer
	}

	seen := countElements(batches)
	for i := 1; i <= count; i++ {
		assert.Equal(t, 1, seen[i], "element %d must appear in exactly one batch", i)
	}
	assert.Len(t, seen, count)
	close(errCh)
	assert.Empty(t, errCh, "backpressure must not silently drop elements")
}

// TestWindowNormalCloseExactlyOnce is the baseline: upstream closes normally,
// every received element is covered by exactly one window batch.
func TestWindowNormalCloseExactlyOnce(t *testing.T) {
	t.Parallel()
	const count = 250
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 16)
	in := make(chan int)

	pl, out := windowPipeline(ctx, in, errCh, 1, 50*time.Millisecond)
	defer pl.Close()

	go func() {
		defer close(in)
		for i := 1; i <= count; i++ {
			in <- i
			time.Sleep(time.Millisecond)
		}
	}()

	var batches [][]int
	for b := range out {
		batches = append(batches, b)
	}
	require.NotEmpty(t, batches)

	seen := countElements(batches)
	for i := 1; i <= count; i++ {
		assert.Equal(t, 1, seen[i], "element %d must appear in exactly one batch", i)
	}
	assert.Len(t, seen, count)
	close(errCh)
	assert.Empty(t, errCh)
}

// TestWindowDoubleCancelIdempotent stresses cancel+Close ordering: canceling
// twice and closing twice must never panic.
func TestWindowDoubleCancelIdempotent(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 16)
	in := make(chan int)
	defer close(in)

	pl, out := windowPipeline(ctx, in, errCh, 1, 30*time.Millisecond)
	cancel()
	cancel()
	pl.Close()
	pl.Close()

	done := make(chan struct{})
	go func() {
		for range out {
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pipeline did not terminate after double cancel")
	}
}

// TestWindowConcurrentPartitionRaces hammers a many-key pipeline to surface
// partition-creation races under -race.
func TestWindowConcurrentPartitionRaces(t *testing.T) {
	t.Parallel()
	const keys = 16
	const perKey = 25
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 16)
	in := make(chan int)

	pl := pipelines.New[int, []int](ctx, sources.FromChannel(in), errCh)
	out := pl.Stream(func(ds datastreams.DataStream[int]) datastreams.DataStream[[]int] {
		ds = ds.FanOut(datastreams.Params{Num: 4})
		keyed := datastreams.KeyBy[int, int](ds, func(v int) int { return v % keys })
		return datastreams.Window[int, int, []int](
			keyed,
			func(win []int) ([]int, error) { return win, nil },
			windower.NewTumbling[int, int](20*time.Millisecond),
			datastreams.Params{SegmentName: "race-window", ShardCount: 8},
		)
	})
	defer pl.Close()

	go func() {
		defer close(in)
		var wg sync.WaitGroup
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func(base int) {
				defer wg.Done()
				for i := 0; i < perKey*keys/4; i++ {
					in <- base + i
				}
			}(w * (perKey * keys / 4))
		}
		wg.Wait()
	}()

	total := 0
	for b := range out.Out() {
		total += len(b)
	}
	assert.Equal(t, perKey*keys, total, "every element must be emitted exactly once")
	close(errCh)
	assert.Empty(t, errCh)
}
