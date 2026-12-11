package a2a

import (
	"context"
	"log"
	"sync"
	"time"
)

const (
	defaultEventRateWindow  = time.Minute
	defaultDeferredEventCap = 2048
	deferredPublishTimeout  = 10 * time.Second
	deferredRetryBackoff    = 200 * time.Millisecond
	deferredDropLogInterval = 500
)

// deferredEvent is a fully-encoded event publication waiting for rate quota.
// Identity is the Nats-Msg-Id, so re-enqueueing the same task/kind/revision
// coalesces in place and JetStream dedup keeps redelivery idempotent.
type deferredEvent struct {
	subject  string
	payload  []byte
	msgID    string
	terminal bool
}

// eventRateLimiter is a sliding-window rate limiter with a bounded deferral
// queue. Events that arrive while the window is full are queued and flushed
// by a background goroutine as soon as quota opens, instead of being dropped.
type eventRateLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	events []time.Time

	queue   []*deferredEvent
	queued  map[string]*deferredEvent
	cap     int
	dropped int

	node     *Node
	logf     func(string, ...any)
	notify   chan struct{}
	stopCh   chan struct{}
	doneCh   chan struct{}
	flushing bool
	stopped  bool
}

func newEventRateLimiter(limit int) *eventRateLimiter {
	return &eventRateLimiter{
		limit:  limit,
		notify: make(chan struct{}, 1),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
}

func (r *eventRateLimiter) rateWindow() time.Duration {
	if r != nil && r.window > 0 {
		return r.window
	}
	return defaultEventRateWindow
}

func (r *eventRateLimiter) queueCap() int {
	if r != nil && r.cap > 0 {
		return r.cap
	}
	return defaultDeferredEventCap
}

// allow reports whether one event may be published now, recording it if so.
// Used for inbound (consume-side) throttling where the caller NAKs instead.
func (r *eventRateLimiter) allow(now time.Time) error {
	if r == nil || r.limit <= 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.tryAllowLocked(now) {
		return TransportError{Code: ErrorOverloaded, Message: "A2A event rate quota exceeded"}
	}
	return nil
}

func (r *eventRateLimiter) tryAllowLocked(now time.Time) bool {
	if r.limit <= 0 {
		return true
	}
	cutoff := now.Add(-r.rateWindow())
	kept := r.events[:0]
	for _, event := range r.events {
		if event.After(cutoff) {
			kept = append(kept, event)
		}
	}
	r.events = kept
	if len(r.events) >= r.limit {
		return false
	}
	r.events = append(r.events, now)
	return true
}

// publishOrDefer publishes immediately when quota allows; otherwise it queues
// the event for the background flusher and returns nil. Once closed, it falls
// back to a direct best-effort publish so terminal notices are not lost.
func (r *eventRateLimiter) publishOrDefer(ctx context.Context, node *Node, logf func(string, ...any), entry deferredEvent) error {
	if r == nil || r.limit <= 0 {
		_, err := node.Publish(ctx, entry.subject, entry.payload, entry.msgID)
		return err
	}
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		_, err := node.Publish(ctx, entry.subject, entry.payload, entry.msgID)
		return err
	}
	if r.tryAllowLocked(time.Now()) {
		r.mu.Unlock()
		_, err := node.Publish(ctx, entry.subject, entry.payload, entry.msgID)
		return err
	}
	r.enqueueLocked(node, logf, &entry)
	r.mu.Unlock()
	return nil
}

func (r *eventRateLimiter) enqueueLocked(node *Node, logf func(string, ...any), entry *deferredEvent) {
	if r.queued == nil {
		r.queued = make(map[string]*deferredEvent)
	}
	if existing, ok := r.queued[entry.msgID]; ok {
		// Same task/kind/revision: coalesce, keep the latest payload.
		*existing = *entry
		return
	}
	if len(r.queue) >= r.queueCap() {
		evicted := false
		if entry.terminal {
			// Terminal events must win over stale progress events.
			for i, queued := range r.queue {
				if !queued.terminal {
					delete(r.queued, queued.msgID)
					r.queue = append(r.queue[:i], r.queue[i+1:]...)
					r.dropped++
					evicted = true
					break
				}
			}
		}
		if !evicted {
			r.dropped++
			if r.dropped == 1 || r.dropped%deferredDropLogInterval == 0 {
				r.logLocked("[a2a] deferred event queue full (cap %d); dropping event %s", r.queueCap(), entry.msgID)
			}
			return
		}
	}
	r.queue = append(r.queue, entry)
	r.queued[entry.msgID] = entry
	if node != nil {
		r.node = node
	}
	if logf != nil {
		r.logf = logf
	}
	r.startFlusherLocked()
	select {
	case r.notify <- struct{}{}:
	default:
	}
}

func (r *eventRateLimiter) startFlusherLocked() {
	if r.flushing || r.stopped {
		return
	}
	r.flushing = true
	go r.flushLoop()
}

// slotWaitLocked returns how long until the next quota slot opens.
// Callers must hold r.mu.
func (r *eventRateLimiter) slotWaitLocked(now time.Time) time.Duration {
	cutoff := now.Add(-r.rateWindow())
	kept := r.events[:0]
	for _, event := range r.events {
		if event.After(cutoff) {
			kept = append(kept, event)
		}
	}
	r.events = kept
	if r.limit <= 0 || len(r.events) < r.limit {
		return 0
	}
	return r.events[0].Add(r.rateWindow()).Sub(now)
}

func (r *eventRateLimiter) flushLoop() {
	defer close(r.doneCh)
	for {
		r.mu.Lock()
		if r.stopped {
			r.mu.Unlock()
			return
		}
		if len(r.queue) == 0 {
			r.mu.Unlock()
			select {
			case <-r.notify:
				continue
			case <-r.stopCh:
				return
			}
		}
		if wait := r.slotWaitLocked(time.Now()); wait > 0 {
			r.mu.Unlock()
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-r.notify:
				timer.Stop()
			case <-r.stopCh:
				timer.Stop()
				return
			}
			continue
		}
		entry := r.queue[0]
		r.queue = r.queue[1:]
		delete(r.queued, entry.msgID)
		r.events = append(r.events, time.Now())
		node := r.node
		r.mu.Unlock()

		if node == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), deferredPublishTimeout)
		_, err := node.Publish(ctx, entry.subject, entry.payload, entry.msgID)
		cancel()
		if err == nil {
			continue
		}
		r.log("[a2a] deferred event publish failed msg=%s: %v", entry.msgID, err)
		r.mu.Lock()
		if r.stopped {
			r.mu.Unlock()
			return
		}
		// Requeue at the head; the consumed quota slot paces retries.
		r.queue = append([]*deferredEvent{entry}, r.queue...)
		r.queued[entry.msgID] = entry
		r.mu.Unlock()
		select {
		case <-time.After(deferredRetryBackoff):
		case <-r.stopCh:
			return
		}
	}
}

// close stops the flusher. Queued events not yet published are dropped; the
// caller is responsible for finalizing task state before closing.
func (r *eventRateLimiter) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return
	}
	r.stopped = true
	close(r.stopCh)
	flushing := r.flushing
	pending := len(r.queue)
	r.mu.Unlock()
	if flushing {
		<-r.doneCh
	}
	if pending > 0 {
		r.log("[a2a] event scheduler closed with %d deferred events unpublished", pending)
	}
}

func (r *eventRateLimiter) deferredLen() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.queue)
}

func (r *eventRateLimiter) droppedCount() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dropped
}

func (r *eventRateLimiter) logLocked(format string, args ...any) {
	if r.logf != nil {
		r.logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

func (r *eventRateLimiter) log(format string, args ...any) {
	if r == nil {
		return
	}
	r.mu.Lock()
	logf := r.logf
	r.mu.Unlock()
	if logf != nil {
		logf(format, args...)
		return
	}
	log.Printf(format, args...)
}
