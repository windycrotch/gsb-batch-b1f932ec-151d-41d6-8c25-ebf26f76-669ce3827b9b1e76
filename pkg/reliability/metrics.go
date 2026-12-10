package reliability

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Metrics is a concurrency-safe set of counters plus a latency histogram.
// All counters are intentionally monotonic within one process; cross-process
// truth is always read back from the durable tables by the verification
// harness.
type Metrics struct {
	Received    atomic.Int64
	Processed   atomic.Int64
	Duplicates  atomic.Int64
	Failed      atomic.Int64
	Retried     atomic.Int64
	Replayed    atomic.Int64
	Recovered   atomic.Int64
	Published   atomic.Int64
	DrainWaited atomic.Int64

	orderLatency *Histogram
}

// NewMetrics creates a Metrics with a latency histogram.
func NewMetrics() *Metrics {
	return &Metrics{orderLatency: NewHistogram(4096)}
}

// ObserveOrderLatency records one order-API latency sample.
func (m *Metrics) ObserveOrderLatency(d time.Duration) { m.orderLatency.Observe(d) }

// OrderLatency returns the order latency histogram.
func (m *Metrics) OrderLatency() *Histogram { return m.orderLatency }

// Snapshot is an immutable point-in-time copy of the counters.
type Snapshot struct {
	Received    int64
	Processed   int64
	Duplicates  int64
	Failed      int64
	Retried     int64
	Replayed    int64
	Recovered   int64
	Published   int64
	DrainWaited int64
}

// Snapshot returns the current counter values.
func (m *Metrics) Snapshot() Snapshot {
	return Snapshot{
		Received:    m.Received.Load(),
		Processed:   m.Processed.Load(),
		Duplicates:  m.Duplicates.Load(),
		Failed:      m.Failed.Load(),
		Retried:     m.Retried.Load(),
		Replayed:    m.Replayed.Load(),
		Recovered:   m.Recovered.Load(),
		Published:   m.Published.Load(),
		DrainWaited: m.DrainWaited.Load(),
	}
}

// Histogram is a bounded, mutex-protected sample reservoir suitable for
// P50/P95/P99 reporting in local verification. It keeps the most recent
// capacity samples (ring buffer).
type Histogram struct {
	mu       sync.Mutex
	samples  []time.Duration
	capacity int
	head     int
	count    int
}

// NewHistogram creates a histogram retaining up to capacity samples.
func NewHistogram(capacity int) *Histogram {
	if capacity <= 0 {
		capacity = 4096
	}
	return &Histogram{samples: make([]time.Duration, capacity), capacity: capacity}
}

// Observe adds a sample.
func (h *Histogram) Observe(d time.Duration) {
	h.mu.Lock()
	h.samples[h.head] = d
	h.head = (h.head + 1) % h.capacity
	if h.count < h.capacity {
		h.count++
	}
	h.mu.Unlock()
}

// Percentile returns the p-th percentile (0..100) of observed samples using
// nearest-rank over a sorted copy.
func (h *Histogram) Percentile(p float64) time.Duration {
	h.mu.Lock()
	n := h.count
	if n == 0 {
		h.mu.Unlock()
		return 0
	}
	cp := make([]time.Duration, n)
	for i := 0; i < n; i++ {
		idx := (h.head - n + i + h.capacity*2) % h.capacity
		cp[i] = h.samples[idx]
	}
	h.mu.Unlock()

	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	rank := int(float64(n)*p/100.0 + 0.999999) // ceil(n*p/100)
	if rank < 1 {
		rank = 1
	}
	if rank > n {
		rank = n
	}
	return cp[rank-1]
}

// Count returns the number of samples.
func (h *Histogram) Count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count
}

// Summary returns P50/P95/P99 and mean.
func (h *Histogram) Summary() HistogramSummary {
	n := h.Count()
	if n == 0 {
		return HistogramSummary{}
	}
	var sum time.Duration
	h.mu.Lock()
	for i := 0; i < h.count; i++ {
		idx := (h.head - h.count + i + h.capacity*2) % h.capacity
		sum += h.samples[idx]
	}
	h.mu.Unlock()
	return HistogramSummary{
		Count: n,
		P50:   h.Percentile(50),
		P95:   h.Percentile(95),
		P99:   h.Percentile(99),
		Mean:  sum / time.Duration(n),
	}
}

// HistogramSummary is the latency report.
type HistogramSummary struct {
	Count int
	P50   time.Duration
	P95   time.Duration
	P99   time.Duration
	Mean  time.Duration
}
