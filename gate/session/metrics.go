package session

import (
	"sort"
	"sync"
	"time"
)

// Histogram 是线程安全的耗时样本直方图，用于接管→旧连接关闭延迟的
// P50/P95/P99 验收统计。
type Histogram struct {
	mu      sync.Mutex
	samples []time.Duration
}

// NewHistogram 创建空直方图。
func NewHistogram() *Histogram {
	return &Histogram{}
}

// Observe 记录一个耗时样本。
func (h *Histogram) Observe(d time.Duration) {
	if d < 0 {
		d = 0
	}
	h.mu.Lock()
	h.samples = append(h.samples, d)
	h.mu.Unlock()
}

// Len 返回样本数。
func (h *Histogram) Len() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.samples)
}

// Reset 清空样本（压测分轮时使用）。
func (h *Histogram) Reset() {
	h.mu.Lock()
	h.samples = make([]time.Duration, 0, len(h.samples))
	h.mu.Unlock()
}

// Snapshot 返回排序后的样本副本。
func (h *Histogram) Snapshot() []time.Duration {
	h.mu.Lock()
	out := make([]time.Duration, len(h.samples))
	copy(out, h.samples)
	h.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// Percentile 返回分位数 q（0..1，例如 0.95）。样本为空时返回 0。
// 采用最近秩法（nearest-rank），与常见压测统计口径一致且确定。
func (h *Histogram) Percentile(q float64) time.Duration {
	sorted := h.Snapshot()
	return Percentile(sorted, q)
}

// Stats 是一次统计结果。
type Stats struct {
	Count int
	Min   time.Duration
	P50   time.Duration
	P95   time.Duration
	P99   time.Duration
	Max   time.Duration
	Mean  time.Duration
}

// Stats 计算直方图的完整统计。
func (h *Histogram) Stats() Stats {
	sorted := h.Snapshot()
	if len(sorted) == 0 {
		return Stats{}
	}
	var sum time.Duration
	for _, d := range sorted {
		sum += d
	}
	return Stats{
		Count: len(sorted),
		Min:   sorted[0],
		P50:   Percentile(sorted, 0.50),
		P95:   Percentile(sorted, 0.95),
		P99:   Percentile(sorted, 0.99),
		Max:   sorted[len(sorted)-1],
		Mean:  sum / time.Duration(len(sorted)),
	}
}

// Percentile 对已排序样本计算最近秩分位数。
func Percentile(sorted []time.Duration, q float64) time.Duration {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if q <= 0 {
		return sorted[0]
	}
	if q >= 1 {
		return sorted[n-1]
	}
	// nearest rank: ceil(q*n)，下标减一。
	idx := int(q*float64(n) + 0.999999999) // ceil
	if idx < 1 {
		idx = 1
	}
	if idx > n {
		idx = n
	}
	return sorted[idx-1]
}
