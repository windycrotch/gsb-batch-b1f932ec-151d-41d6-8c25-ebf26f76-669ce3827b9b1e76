package windower

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestSlidingBatch_next(t *testing.T) {
	type testCase[T any] struct {
		name           string
		initialRecords []record[T]
		covered        int // leading records already emitted by prior windows
		windowDuration time.Duration
		now            time.Time
		want           []T
	}

	now := time.Now()

	tests := []testCase[int]{
		{
			name:           "no records",
			initialRecords: nil,
			windowDuration: time.Second,
			now:            now,
			want:           []int{},
		},
		{
			name: "all records within window",
			initialRecords: []record[int]{
				{val: 1, ts: now.Add(-500 * time.Millisecond)},
				{val: 2, ts: now.Add(-200 * time.Millisecond)},
			},
			covered:        2,
			windowDuration: time.Second,
			now:            now,
			want:           []int{1, 2},
		},
		{
			name: "some records outside window",
			initialRecords: []record[int]{
				{val: 1, ts: now.Add(-2 * time.Second)},
				{val: 2, ts: now.Add(-500 * time.Millisecond)},
				{val: 3, ts: now.Add(-100 * time.Millisecond)},
			},
			covered:        3,
			windowDuration: time.Second,
			now:            now,
			want:           []int{2, 3},
		},
		{
			name: "all records outside window",
			initialRecords: []record[int]{
				{val: 1, ts: now.Add(-3 * time.Second)},
				{val: 2, ts: now.Add(-2 * time.Second)},
			},
			covered:        2,
			windowDuration: time.Second,
			now:            now,
			want:           []int{},
		},
		{
			name: "record exactly at the window boundary is not re-emitted",
			// ts == now-windowDuration was covered by the previous window and
			// must be evicted, not emitted again.
			initialRecords: []record[int]{
				{val: 1, ts: now.Add(-time.Second)},
				{val: 2, ts: now.Add(-500 * time.Millisecond)},
			},
			covered:        2,
			windowDuration: time.Second,
			now:            now,
			want:           []int{2},
		},
		{
			name: "expired record that was never emitted is not silently dropped",
			// Timer lateness or coarse wall-clock granularity can leave a
			// record older than the window before its first emission. It must
			// still be emitted exactly once rather than vanish.
			initialRecords: []record[int]{
				{val: 1, ts: now.Add(-3 * time.Second)}, // covered earlier
				{val: 2, ts: now.Add(-2 * time.Second)}, // expired but never emitted
				{val: 3, ts: now.Add(-500 * time.Millisecond)},
			},
			covered:        1,
			windowDuration: time.Second,
			now:            now,
			want:           []int{2, 3},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sb := &SlidingBatch[int]{
				items:   tt.initialRecords, // copy to avoid mutation across cases
				covered: tt.covered,
				mu:      sync.RWMutex{},
			}
			got := sb.Next(tt.windowDuration, tt.now)

			assert.Len(t, got, len(tt.want))
			assert.ElementsMatch(t, got, tt.want, "unexpected result")
		})
	}
}

func TestSlidingBatch_DrainUncovered(t *testing.T) {
	now := time.Now()
	sb := &SlidingBatch[int]{
		items: []record[int]{
			{val: 1, ts: now.Add(-2 * time.Second)},
			{val: 2, ts: now.Add(-time.Second)},
			{val: 3, ts: now.Add(-500 * time.Millisecond)},
			{val: 4, ts: now},
		},
		covered: 2, // records 1 and 2 were emitted by previous windows
	}

	// Only records never covered by a previous emission are drained; records
	// already emitted are discarded, not delivered twice.
	got := sb.DrainUncovered()
	assert.Equal(t, []int{3, 4}, got)
	assert.Equal(t, 0, sb.Len(), "drain must leave the batch empty")

	assert.Nil(t, sb.DrainUncovered(), "draining an empty batch returns nil")
}

func TestSliding(t *testing.T) {
	testcases := []struct {
		name         string
		interval     time.Duration
		slide        time.Duration
		pushInterval time.Duration
		pushCount    int
		gapDur       time.Duration // idle time between the last push and Close
		windowCount  int
	}{
		{
			name:         "interval: exactly two windows",
			interval:     500 * time.Millisecond,
			slide:        500 * time.Millisecond,
			pushInterval: 100 * time.Millisecond,
			pushCount:    8,
			windowCount:  2,
		},
		{
			name:         "No windows",
			interval:     200 * time.Millisecond,
			slide:        500 * time.Millisecond,
			pushInterval: 0 * time.Millisecond,
			pushCount:    0,
			windowCount:  0,
		},
		{
			// Pushes span 800ms; ticks fire at 200/400/600/800/1000ms.
			// The final tick at 1000ms covers items 6-8, and the final flush
			// on Close (at ~1050ms, safely between ticks) finds nothing new,
			// so exactly 5 windows are emitted.
			name:         "Overlapping windows",
			interval:     500 * time.Millisecond,
			slide:        200 * time.Millisecond,
			pushInterval: 100 * time.Millisecond,
			pushCount:    8,
			gapDur:       250 * time.Millisecond,
			windowCount:  5,
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out := make(chan []int, 10)
			s := NewSliding[int, string](tc.interval, tc.slide)
			go func() {
				defer close(out)
				p := s.Create(context.Background(), out)
				for i := 1; i <= tc.pushCount; i++ {
					p.Push(newTestElement(i))
					time.Sleep(tc.pushInterval)
				}
				time.Sleep(tc.gapDur)
				s.Close()
			}()

			var results [][]int
			for w := range out {
				results = append(results, w)
			}
			assert.Equal(t, tc.windowCount, len(results), "unexpected number of windows")
		})
	}
}

// TestSlidingIntervalExactlyOnce verifies that with SlideInterval ==
// WindowDuration, every pushed element is covered by exactly one emitted
// window across normal operation and the shutdown flush.
func TestSlidingIntervalExactlyOnce(t *testing.T) {
	t.Parallel()
	const pushCount = 20
	out := make(chan []int, 2*pushCount)
	s := NewInterval[int, string](150 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		defer close(out)
		defer close(done)
		p := s.Create(context.Background(), out)
		for i := 1; i <= pushCount; i++ {
			p.Push(newTestElement(i))
			time.Sleep(20 * time.Millisecond)
		}
		s.Close()
	}()

	seen := make(map[int]int)
	for w := range out {
		for _, v := range w {
			seen[v]++
		}
	}
	for i := 1; i <= pushCount; i++ {
		assert.Equal(t, 1, seen[i], "element %d must appear in exactly one window", i)
	}
	assert.Len(t, seen, pushCount, "no phantom elements may appear")
}

func TestNewSliding(t *testing.T) {
	t.Parallel()
	s := NewSliding[int, string](200*time.Millisecond, 50*time.Millisecond)
	assert.NotNil(t, s)
}
func TestNewInterval(t *testing.T) {
	out := make(chan []int, 10)
	i := NewInterval[int, string](200*time.Millisecond).Create(context.Background(), out)
	assert.NotNil(t, i)
}
func BenchmarkSlidingWindow(b *testing.B) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := make(chan []int, 50)
	w := NewSliding[int, string](100*time.Millisecond, 50*time.Millisecond).Create(ctx, out)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
				w.Push(newTestElement(1))
				w.Push(newTestElement(2))
				w.Push(newTestElement(3))
			}
		}
	}()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w.Push(newTestElement(4))
		w.Push(newTestElement(5))
		w.Push(newTestElement(6))
	}
	b.StopTimer()
	b.ReportAllocs()
}
