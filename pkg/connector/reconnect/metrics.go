package reconnect

import (
	"sort"
	"sync"
	"time"
)

// LatencyRecorder collects reconnect trigger->connected durations and computes
// percentiles. Safe for concurrent use across the 50 simulated sessions.
//
// The default recorder keeps every sample (the 50x20 scenario has exactly
// 1000). NewBoundedLatencyRecorder keeps a fixed-size ring of the most recent
// samples so a multi-hour soak cannot grow memory with latency history.
type LatencyRecorder struct {
	mu      sync.Mutex
	samples []time.Duration
	head    int
	cap     int // 0 means unbounded
	total   int64
}

// NewLatencyRecorder creates an unbounded empty recorder.
func NewLatencyRecorder() *LatencyRecorder { return &LatencyRecorder{} }

// NewBoundedLatencyRecorder creates a recorder retaining at most capacity
// samples (ring buffer; newest samples overwrite the oldest).
func NewBoundedLatencyRecorder(capacity int) *LatencyRecorder {
	if capacity < 1 {
		capacity = 1
	}
	return &LatencyRecorder{samples: make([]time.Duration, 0, capacity), cap: capacity}
}

// Record adds one latency sample.
func (r *LatencyRecorder) Record(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total++
	if r.cap <= 0 {
		r.samples = append(r.samples, d)
		return
	}
	if len(r.samples) < r.cap {
		r.samples = append(r.samples, d)
		return
	}
	r.samples[r.head] = d
	r.head = (r.head + 1) % r.cap
}

// TotalRecorded returns the number of Record calls including ring-overwritten
// samples.
func (r *LatencyRecorder) TotalRecorded() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// Count returns the number of retained samples.
func (r *LatencyRecorder) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.samples)
}

// Snapshot returns a sorted copy of the retained samples.
func (r *LatencyRecorder) Snapshot() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]time.Duration, len(r.samples))
	copy(out, r.samples)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Percentile returns the p-th percentile (0..100) using the nearest-rank method
// on a sorted copy. An empty recorder returns 0.
func (r *LatencyRecorder) Percentile(p float64) time.Duration {
	sorted := r.Snapshot()
	return PercentileSorted(sorted, p)
}

// PercentileSorted computes the nearest-rank percentile of an already sorted
// slice. p is in [0,100].
func PercentileSorted(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	if p <= 0 {
		return sorted[0]
	}
	if p >= 100 {
		return sorted[len(sorted)-1]
	}
	rank := int(float64(len(sorted))*p/100.0 + 0.999999) // ceil(n*p/100)
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

// Summary is the reportable latency distribution.
type LatencySummary struct {
	Count int           `json:"count"`
	Min   time.Duration `json:"min"`
	P50   time.Duration `json:"p50"`
	P95   time.Duration `json:"p95"`
	P99   time.Duration `json:"p99"`
	Max   time.Duration `json:"max"`
	Mean  time.Duration `json:"mean"`
}

// Summarize computes the distribution of recorded samples.
func (r *LatencyRecorder) Summarize() LatencySummary {
	sorted := r.Snapshot()
	if len(sorted) == 0 {
		return LatencySummary{}
	}
	var sum time.Duration
	for _, d := range sorted {
		sum += d
	}
	return LatencySummary{
		Count: len(sorted),
		Min:   sorted[0],
		P50:   PercentileSorted(sorted, 50),
		P95:   PercentileSorted(sorted, 95),
		P99:   PercentileSorted(sorted, 99),
		Max:   sorted[len(sorted)-1],
		Mean:  sum / time.Duration(len(sorted)),
	}
}

// Budget thresholds from the task contract.
const (
	// BudgetP95 is the maximum allowed P95 reconnect recovery latency.
	BudgetP95 = 800 * time.Millisecond
	// BudgetP99 is the maximum allowed P99 reconnect recovery latency.
	BudgetP99 = 2 * time.Second
	// BudgetMemoryGrowth is the maximum allowed resident-memory growth after
	// the 30-minute reconnect soak.
	BudgetMemoryGrowth = 0.15
)
