package reliability

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
)

// Logger is the minimal logging surface workers need. *log.Logger satisfies it.
type Logger interface {
	Printf(format string, v ...any)
}

type stdLogger struct{}

func (stdLogger) Printf(format string, v ...any) { log.Printf(format, v...) }

// OutboxDispatcher relays durable outbox events to a Sink. It is safe to run
// exactly one dispatcher per database (the claim protocol also makes multiple
// dispatchers safe, but one is the normal deployment).
type OutboxDispatcher struct {
	store        *Store
	sink         Sink
	metrics      *Metrics
	logger       Logger
	workerID     string
	batchSize    int
	concurrency  int
	pollInterval time.Duration
	lease        time.Duration
	baseBackoff  time.Duration
	maxBackoff   time.Duration
	kick         chan struct{}
}

// OutboxOption configures an OutboxDispatcher.
type OutboxOption func(*OutboxDispatcher)

// WithOutboxConcurrency sets the number of concurrent publish workers.
func WithOutboxConcurrency(n int) OutboxOption {
	return func(d *OutboxDispatcher) {
		if n > 0 {
			d.concurrency = n
		}
	}
}

// WithOutboxPollInterval sets the polling interval for new due events.
func WithOutboxPollInterval(d time.Duration) OutboxOption {
	return func(o *OutboxDispatcher) {
		if d > 0 {
			o.pollInterval = d
		}
	}
}

// WithOutboxLease sets the claim lease duration (crash recovery window).
func WithOutboxLease(d time.Duration) OutboxOption {
	return func(o *OutboxDispatcher) {
		if d > 0 {
			o.lease = d
		}
	}
}

// WithOutboxLogger injects a logger.
func WithOutboxLogger(l Logger) OutboxOption {
	return func(d *OutboxDispatcher) {
		if l != nil {
			d.logger = l
		}
	}
}

// NewOutboxDispatcher creates a dispatcher.
func NewOutboxDispatcher(store *Store, sink Sink, metrics *Metrics, opts ...OutboxOption) *OutboxDispatcher {
	d := &OutboxDispatcher{
		store:        store,
		sink:         sink,
		metrics:      metrics,
		logger:       stdLogger{},
		workerID:     fmt.Sprintf("outbox-%d", time.Now().UnixNano()),
		batchSize:    32,
		concurrency:  4,
		pollInterval: 20 * time.Millisecond,
		lease:        30 * time.Second,
		baseBackoff:  20 * time.Millisecond,
		maxBackoff:   5 * time.Second,
		kick:         make(chan struct{}, 1),
	}
	for _, opt := range opts {
		opt(d)
	}
	if metrics == nil {
		d.metrics = NewMetrics()
	}
	return d
}

// Kick asks the dispatcher to scan immediately (non-blocking).
func (d *OutboxDispatcher) Kick() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// AddEvent appends an outbox row. It is intended to be called INSIDE the same
// transaction as the business write (use AddEventTx).
func AddEventTx(tx *gorm.DB, clock Clock, ev *Event, maxAttempts int) (*OutboxRecord, error) {
	now := clock.Now()
	rec := &OutboxRecord{
		AggregateType: ev.AggregateType,
		AggregateID:   ev.AggregateID,
		Topic:         ev.Topic,
		Key:           ev.Key,
		Payload:       ev.Payload,
		Status:        OutboxPending,
		MaxAttempts:   maxAttempts,
		AvailableAt:   now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := tx.Create(rec).Error; err != nil {
		return nil, err
	}
	return rec, nil
}

// AddEvent appends an outbox row in its own transaction (convenience for
// paths that do not share a business transaction).
func (d *OutboxDispatcher) AddEvent(ctx context.Context, ev *Event) (*OutboxRecord, error) {
	now := d.store.Clock.Now()
	rec := &OutboxRecord{
		AggregateType: ev.AggregateType,
		AggregateID:   ev.AggregateID,
		Topic:         ev.Topic,
		Key:           ev.Key,
		Payload:       ev.Payload,
		Status:        OutboxPending,
		AvailableAt:   now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := d.store.DB.WithContext(ctx).Create(rec).Error; err != nil {
		return nil, err
	}
	d.Kick()
	return rec, nil
}

// ClaimDue atomically claims up to batch due PENDING rows.
func (s *Store) ClaimDueOutbox(ctx context.Context, workerID string, batch int, lease time.Duration) ([]*OutboxRecord, error) {
	now := s.Clock.Now()
	var candidates []*OutboxRecord
	if err := s.DB.WithContext(ctx).
		Where("status = ? AND available_at <= ?", OutboxPending, now).
		Order("id ASC").Limit(batch).
		Find(&candidates).Error; err != nil {
		return nil, err
	}
	claimed := make([]*OutboxRecord, 0, len(candidates))
	for _, rec := range candidates {
		res := s.DB.WithContext(ctx).Model(&OutboxRecord{}).
			Where("id = ? AND status = ?", rec.ID, OutboxPending).
			Updates(map[string]any{
				"status":       OutboxProcessing,
				"locked_by":    workerID,
				"locked_until": now.Add(lease),
				"updated_at":   now,
			})
		if res.Error != nil {
			return claimed, res.Error
		}
		if res.RowsAffected == 1 {
			rec.Status = OutboxProcessing
			claimed = append(claimed, rec)
		}
	}
	return claimed, nil
}

// Run starts the relay loop and blocks until the lifecycle stops it. It is
// normally launched via lc.Go(d.Run).
func (d *OutboxDispatcher) Run(lc *Lifecycle) {
	ctx := lc.Root()

	if n, err := d.store.RequeueInterruptedOutbox(ctx); err != nil {
		d.logger.Printf("reliability outbox: requeue interrupted claims failed: %v", err)
	} else if n > 0 {
		d.metrics.Recovered.Add(n)
		d.logger.Printf("reliability outbox: recovered %d interrupted claimed records", n)
	}

	sem := make(chan struct{}, d.concurrency)
	ticker := time.NewTicker(d.pollInterval)
	defer ticker.Stop()

	d.dispatchOnce(lc, sem)
	for {
		select {
		case <-lc.Stop():
			return
		case <-lc.Root().Done():
			return
		case <-ticker.C:
			d.dispatchOnce(lc, sem)
		case <-d.kick:
			d.dispatchOnce(lc, sem)
		}
	}
}

var outboxWorkerSeq atomic.Int64

func (d *OutboxDispatcher) dispatchOnce(lc *Lifecycle, sem chan struct{}) {
	recs, err := d.store.ClaimDueOutbox(lc.Root(), d.workerID+fmt.Sprintf("-%d", outboxWorkerSeq.Add(1)), d.batchSize, d.lease)
	if err != nil {
		d.logger.Printf("reliability outbox: claim failed: %v", err)
		return
	}
	for _, rec := range recs {
		select {
		case sem <- struct{}{}:
		case <-lc.Stop():
			// Put the claimed-but-not-started record back to PENDING.
			_ = d.releaseClaim(rec.ID)
			continue
		}
		releaseTrack := lc.Track()
		go func(rec *OutboxRecord) {
			defer releaseTrack()
			defer func() { <-sem }()
			d.processOne(lc, rec)
		}(rec)
	}
}

func (d *OutboxDispatcher) processOne(lc *Lifecycle, rec *OutboxRecord) {
	ctx := lc.Drain()
	ev := &Event{
		AggregateType: rec.AggregateType,
		AggregateID:   rec.AggregateID,
		Topic:         rec.Topic,
		Key:           rec.Key,
		Payload:       rec.Payload,
	}
	if err := d.sink.Publish(ctx, ev); err != nil {
		d.metrics.Failed.Add(1)
		d.scheduleRetry(rec, err)
		return
	}
	now := d.store.Clock.Now()
	err := d.store.DB.WithContext(context.Background()).Model(&OutboxRecord{}).Where("id = ?", rec.ID).
		Updates(map[string]any{
			"status":        OutboxDone,
			"locked_by":     "",
			"locked_until":  nil,
			"last_error":    "",
			"updated_at":    now,
			"dispatched_at": now,
		}).Error
	if err != nil {
		// The publish succeeded but the state write failed; the lease expiry
		// or retry path will redeliver (sink must be idempotent) and then
		// mark done.
		d.logger.Printf("reliability outbox: mark done id=%d failed: %v", rec.ID, err)
		d.scheduleRetry(rec, err)
		return
	}
	d.metrics.Published.Add(1)
}

func (d *OutboxDispatcher) scheduleRetry(rec *OutboxRecord, cause error) {
	attempts := rec.Attempts + 1
	now := d.store.Clock.Now()
	if rec.MaxAttempts > 0 && attempts >= rec.MaxAttempts {
		_ = d.store.DB.WithContext(context.Background()).Model(&OutboxRecord{}).Where("id = ?", rec.ID).
			Updates(map[string]any{
				"status":       OutboxDead,
				"attempts":     attempts,
				"last_error":   truncate(cause.Error(), 500),
				"locked_by":    "",
				"locked_until": nil,
				"updated_at":   now,
			}).Error
		d.logger.Printf("reliability outbox: id=%d dead after %d attempts: %v", rec.ID, attempts, cause)
		return
	}
	delay := ExponentialBackoff(attempts, d.baseBackoff, d.maxBackoff)
	_ = d.store.DB.WithContext(context.Background()).Model(&OutboxRecord{}).Where("id = ?", rec.ID).
		Updates(map[string]any{
			"status":       OutboxPending,
			"attempts":     attempts,
			"last_error":   truncate(cause.Error(), 500),
			"available_at": now.Add(delay),
			"locked_by":    "",
			"locked_until": nil,
			"updated_at":   now,
		}).Error
	d.metrics.Retried.Add(1)
}

func (d *OutboxDispatcher) releaseClaim(id int64) error {
	return d.store.DB.WithContext(context.Background()).Model(&OutboxRecord{}).Where("id = ?", id).
		Updates(map[string]any{
			"status":       OutboxPending,
			"locked_by":    "",
			"locked_until": nil,
			"available_at": d.store.Clock.Now(),
			"updated_at":   d.store.Clock.Now(),
		}).Error
}

// Replay resets one or more DEAD/FAILED (or any non-done) outbox rows to
// PENDING for immediate redelivery.
func (d *OutboxDispatcher) Replay(ctx context.Context, ids ...int64) (int64, error) {
	q := d.store.DB.WithContext(ctx).Model(&OutboxRecord{}).
		Where("status IN ?", []string{OutboxDead, OutboxPending, OutboxProcessing})
	if len(ids) > 0 {
		q = q.Where("id IN ?", ids)
	}
	res := q.Updates(map[string]any{
		"status":       OutboxPending,
		"available_at": d.store.Clock.Now(),
		"locked_by":    "",
		"locked_until": nil,
		"last_error":   "",
		"updated_at":   d.store.Clock.Now(),
	})
	if res.Error != nil {
		return 0, res.Error
	}
	d.metrics.Replayed.Add(res.RowsAffected)
	d.Kick()
	return res.RowsAffected, nil
}

// CountByStatus returns outbox row counts grouped by status.
func (d *OutboxDispatcher) CountByStatus(ctx context.Context) (map[string]int64, error) {
	return CountRecordsByStatus(ctx, d.store.DB, &OutboxRecord{})
}

// CountRecordsByStatus is a small helper for observability.
func CountRecordsByStatus(ctx context.Context, db *gorm.DB, model any) (map[string]int64, error) {
	type row struct {
		Status string
		N      int64
	}
	var rows []row
	if err := db.WithContext(ctx).Model(model).Select("status, count(*) AS n").Group("status").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.Status] = r.N
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
