package reconnect

import (
	"sort"
	"sync"
)

// ProgressTracker is the message-processing position for one session. It enforces
// two invariants that the bridge relies on after every reconnect:
//
//   - Per-thread high-water marks are monotonic: a reconnect must never move
//     the pull/backfill position backwards.
//   - Every delivered message ID is remembered so a redelivered historical
//     batch (server replay, re-handled initial table, cached sync cursor lag)
//     is suppressed instead of being delivered to Matrix twice.
//
// The tracker is safe for concurrent use; the Session processes batches from a
// single pump, but tests and the stress runner inspect it concurrently.
type ProgressTracker struct {
	mu sync.Mutex

	// highWater[threadID] = highest committed per-thread sequence.
	highWater map[string]int64
	// seen is the set of fully processed message IDs.
	seen map[string]struct{}
	// delivered is the ordered list of IDs that passed the dedupe filter and
	// were handed to the sink. It is the observable "delivered stream".
	delivered []string
	// suppressed counts redeliveries filtered by the seen set.
	suppressed int64
	// regressionsRejected counts attempts to lower a high-water mark.
	regressionsRejected int64
}

// NewProgressTracker creates an empty tracker.
func NewProgressTracker() *ProgressTracker {
	return &ProgressTracker{
		highWater: make(map[string]int64),
		seen:      make(map[string]struct{}),
	}
}

// IsSeen reports whether id has already been committed/delivered.
func (p *ProgressTracker) IsSeen(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.seen[id]
	return ok
}

// HighWater returns the committed sequence for threadID (0 if unknown).
func (p *ProgressTracker) HighWater(threadID string) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.highWater[threadID]
}

// HighWaterSnapshot returns a copy of all per-thread positions.
func (p *ProgressTracker) HighWaterSnapshot() map[string]int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int64, len(p.highWater))
	for k, v := range p.highWater {
		out[k] = v
	}
	return out
}

// CommitMessage records one processed message. If its ID was already seen the
// message is counted as a suppressed redelivery and returns delivered=false.
// Otherwise the ID is recorded and the thread high-water is advanced to seq
// (never backwards).
func (p *ProgressTracker) CommitMessage(msg *Message) (delivered bool, suppressed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if msg == nil || msg.ID == "" {
		return false, false
	}
	if _, ok := p.seen[msg.ID]; ok {
		p.suppressed++
		return false, true
	}
	p.seen[msg.ID] = struct{}{}
	p.delivered = append(p.delivered, msg.ID)
	if msg.Seq > p.highWater[msg.ThreadID] {
		p.highWater[msg.ThreadID] = msg.Seq
	} else if msg.Seq < p.highWater[msg.ThreadID] {
		p.regressionsRejected++
	}
	return true, false
}

// AddSuppressed records one redelivered message that was filtered by the
// seen-set before reaching the sink.
func (p *ProgressTracker) AddSuppressed() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.suppressed++
}

// CommitDelivered records a message after the downstream sink accepted it:
// the ID enters the seen-set and the per-thread high-water advances
// monotonically. The caller must have checked IsSeen first.
func (p *ProgressTracker) CommitDelivered(msg *Message) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if msg == nil || msg.ID == "" {
		return
	}
	if _, ok := p.seen[msg.ID]; ok {
		p.suppressed++
		return
	}
	p.seen[msg.ID] = struct{}{}
	p.delivered = append(p.delivered, msg.ID)
	if msg.Seq > p.highWater[msg.ThreadID] {
		p.highWater[msg.ThreadID] = msg.Seq
	} else if msg.Seq < p.highWater[msg.ThreadID] {
		p.regressionsRejected++
	}
}

// AdvanceHighWater explicitly raises a thread position (used for range
// commits). Lower values are ignored and counted as rejected regressions.
func (p *ProgressTracker) AdvanceHighWater(threadID string, seq int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if seq > p.highWater[threadID] {
		p.highWater[threadID] = seq
	} else if seq < p.highWater[threadID] {
		p.regressionsRejected++
	}
}

// DeliveredIDs returns a copy of the delivered message IDs in delivery order.
func (p *ProgressTracker) DeliveredIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.delivered))
	copy(out, p.delivered)
	return out
}

// DeliveredCount returns the number of unique messages actually delivered.
func (p *ProgressTracker) DeliveredCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.delivered)
}

// SuppressedCount returns how many redelivered messages were filtered.
func (p *ProgressTracker) SuppressedCount() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.suppressed
}

// RegressionRejectedCount returns how many backward position updates were refused.
func (p *ProgressTracker) RegressionRejectedCount() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.regressionsRejected
}

// AssertMonotonic verifies that the given snapshot never exceeds the current
// positions (used by tests after reconnect storms).
func (p *ProgressTracker) AssertMonotonic(before map[string]int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for thread, seq := range before {
		if p.highWater[thread] < seq {
			return false
		}
	}
	return true
}

// SortedThreadIDs returns thread IDs sorted (for deterministic reports).
func (p *ProgressTracker) SortedThreadIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]string, 0, len(p.highWater))
	for id := range p.highWater {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}
