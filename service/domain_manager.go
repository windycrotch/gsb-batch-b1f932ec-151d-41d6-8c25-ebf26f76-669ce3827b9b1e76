// Package service provides the DDNS service implementation.
package service

import (
	"context"
	"log/slog"
	"time"

	"github.com/database64128/ddns-go/producer"
	"github.com/database64128/ddns-go/provider"
	"github.com/database64128/ddns-go/tslog"
)

// Default values for the domain manager's convergence policy.
const (
	// DefaultQuickDelay is how long the manager waits for a follow-up change
	// before synchronizing an isolated address change. Keeping this small keeps
	// end-to-end latency low for stable addresses.
	DefaultQuickDelay = 25 * time.Millisecond

	// DefaultSettleWindow is how long the source must stay quiet before a
	// jittering address is synchronized. Changes that arrive during the window
	// are merged into a single sync.
	DefaultSettleWindow = 2 * time.Second

	// DefaultWriteBudget is the maximum number of write requests (create,
	// update, delete) the manager issues to the provider within
	// DefaultWriteBudgetWindow.
	DefaultWriteBudget = 6

	// DefaultWriteBudgetWindow is the rolling window over which write requests
	// are counted.
	DefaultWriteBudgetWindow = time.Minute

	// DefaultConvergenceDeadline bounds how long the rolling write budget may
	// delay a synchronization once the source has settled. It guarantees that a
	// stable address converges even if the budget was recently spent.
	DefaultConvergenceDeadline = 8 * time.Second

	// DefaultRetryMin is the initial delay before retrying a failed fetch or
	// sync.
	DefaultRetryMin = 500 * time.Millisecond

	// DefaultRetryMax is the maximum delay before retrying a failed fetch or
	// sync. Together with the small initial delay this bounds the time to
	// catch up after an API outage to a few seconds.
	DefaultRetryMax = 5 * time.Second

	// DefaultSyncTimeout bounds a single synchronization attempt so that a
	// shutdown signal cannot leave the process hanging. If an attempt does not
	// complete within this time, the keeper rolls back its partial writes.
	DefaultSyncTimeout = 3 * time.Second

	// DefaultAbandonDelay is the grace period between a shutdown signal and
	// aborting an in-flight sync. If the sync finishes within the grace period
	// it is allowed to complete; otherwise it is abandoned and rolled back.
	DefaultAbandonDelay = 1200 * time.Millisecond
)

// DomainManagerOptions configures the convergence behavior of a [DomainManager].
type DomainManagerOptions struct {
	// QuickDelay is how long to wait for a follow-up change before
	// synchronizing an isolated address change.
	QuickDelay time.Duration

	// SettleWindow is how long the source must stay quiet before a jittering
	// address is synchronized.
	SettleWindow time.Duration

	// WriteBudget is the maximum number of write requests in WriteBudgetWindow.
	WriteBudget int

	// WriteBudgetWindow is the rolling window over which write requests are counted.
	WriteBudgetWindow time.Duration

	// ConvergenceDeadline bounds how long the write budget may delay a sync
	// once the source has settled.
	ConvergenceDeadline time.Duration

	// RetryMin is the initial delay before retrying a failed fetch or sync.
	RetryMin time.Duration

	// RetryMax is the maximum delay before retrying a failed fetch or sync.
	RetryMax time.Duration

	// SyncTimeout bounds a single synchronization attempt.
	SyncTimeout time.Duration

	// AbandonDelay is the grace period before an in-flight sync is abandoned
	// after a shutdown signal.
	AbandonDelay time.Duration
}

// DefaultDomainManagerOptions returns the default domain manager options.
func DefaultDomainManagerOptions() DomainManagerOptions {
	return DomainManagerOptions{
		QuickDelay:          DefaultQuickDelay,
		SettleWindow:        DefaultSettleWindow,
		WriteBudget:         DefaultWriteBudget,
		WriteBudgetWindow:   DefaultWriteBudgetWindow,
		ConvergenceDeadline: DefaultConvergenceDeadline,
		RetryMin:            DefaultRetryMin,
		RetryMax:            DefaultRetryMax,
		SyncTimeout:         DefaultSyncTimeout,
		AbandonDelay:        DefaultAbandonDelay,
	}
}

func (o DomainManagerOptions) normalize() DomainManagerOptions {
	d := DefaultDomainManagerOptions()
	if o.QuickDelay <= 0 {
		o.QuickDelay = d.QuickDelay
	}
	if o.SettleWindow <= 0 {
		o.SettleWindow = d.SettleWindow
	}
	if o.WriteBudget <= 0 {
		o.WriteBudget = d.WriteBudget
	}
	if o.WriteBudgetWindow <= 0 {
		o.WriteBudgetWindow = d.WriteBudgetWindow
	}
	if o.ConvergenceDeadline <= 0 {
		o.ConvergenceDeadline = d.ConvergenceDeadline
	}
	if o.RetryMin <= 0 {
		o.RetryMin = d.RetryMin
	}
	if o.RetryMax < o.RetryMin {
		o.RetryMax = max(d.RetryMax, o.RetryMin)
	}
	if o.SyncTimeout <= 0 {
		o.SyncTimeout = d.SyncTimeout
	}
	if o.AbandonDelay <= 0 {
		o.AbandonDelay = d.AbandonDelay
	}
	return o
}

// DomainManager manages the DNS records of a domain.
//
// It receives IP address changes from the producer channels, merges rapid
// changes into a single synchronization, rate-limits provider write requests,
// retries failed API calls with bounded backoff, and ensures a shutdown signal
// leaves the managed records either fully synchronized or rolled back to their
// previous state.
type DomainManager struct {
	v4ch   <-chan producer.Message
	v6ch   <-chan producer.Message
	keeper provider.RecordKeeper
	logger *tslog.Logger
	opts   DomainManagerOptions

	// cachedMessage is the latest source state fed to the keeper.
	cachedMessage producer.Message
	isFed         bool

	// writeTimes holds the timestamps of write requests issued within the
	// rolling budget window.
	writeTimes []time.Time
}

// NewDomainManager creates a new [DomainManager] with the default options.
func NewDomainManager(
	v4ch, v6ch <-chan producer.Message,
	keeper provider.RecordKeeper,
	logger *tslog.Logger,
) *DomainManager {
	return NewDomainManagerWithOptions(v4ch, v6ch, keeper, logger, DefaultDomainManagerOptions())
}

// NewDomainManagerWithOptions creates a new [DomainManager] with the given options.
func NewDomainManagerWithOptions(
	v4ch, v6ch <-chan producer.Message,
	keeper provider.RecordKeeper,
	logger *tslog.Logger,
	opts DomainManagerOptions,
) *DomainManager {
	return &DomainManager{
		v4ch:   v4ch,
		v6ch:   v6ch,
		keeper: keeper,
		logger: logger,
		opts:   opts.normalize(),
	}
}

// logStage logs a message annotated with the current stage of the sync lifecycle.
func (m *DomainManager) logStage(level slog.Level, stage, msg string, attrs ...slog.Attr) {
	attrs = append(attrs, slog.String("stage", stage))
	m.logger.Log(level, msg, attrs...)
}

// readMessage waits for an IP address change until the deadline.
//
// A zero deadline means no deadline. It returns the latest message, whether any
// address changed, and whether the context was canceled. Closed channels are
// set to nil.
func (m *DomainManager) readMessage(
	ctx context.Context, cur producer.Message, deadline time.Time,
) (msg producer.Message, changed, canceled bool) {
	msg = cur

	var timeout <-chan time.Time
	if !deadline.IsZero() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		timeout = timer.C
	}

	for m.v4ch != nil || m.v6ch != nil {
		select {
		case <-ctx.Done():
			return cur, false, true
		case <-timeout:
			return msg, changed, false
		case v4msg, ok := <-m.v4ch:
			if !ok {
				m.v4ch = nil
				continue
			}
			if v4msg.IPv4 != msg.IPv4 {
				msg.IPv4 = v4msg.IPv4
				changed = true
			}
			// Absorb a companion update non-blockingly so that a single nudge
			// on the other channel does not force an extra round-trip.
			if m.v6ch != nil {
				select {
				case v6msg, ok := <-m.v6ch:
					if ok {
						if v6msg.IPv6 != msg.IPv6 {
							msg.IPv6 = v6msg.IPv6
							changed = true
						}
					} else {
						m.v6ch = nil
					}
				default:
				}
			}
		case v6msg, ok := <-m.v6ch:
			if !ok {
				m.v6ch = nil
				continue
			}
			if v6msg.IPv6 != msg.IPv6 {
				msg.IPv6 = v6msg.IPv6
				changed = true
			}
			if m.v4ch != nil {
				select {
				case v4msg, ok := <-m.v4ch:
					if ok {
						if v4msg.IPv4 != msg.IPv4 {
							msg.IPv4 = v4msg.IPv4
							changed = true
						}
					} else {
						m.v4ch = nil
					}
				default:
				}
			}
		}
	}

	// All channels are closed; only the deadline or cancellation remains.
	select {
	case <-ctx.Done():
		return cur, false, true
	case <-timeout:
		return msg, changed, false
	}
}

// feed feeds the current source state to the keeper, skipping no-op feeds.
func (m *DomainManager) feed(msg producer.Message) {
	if m.isFed && msg == m.cachedMessage {
		return
	}
	m.cachedMessage = msg
	m.keeper.FeedSourceState(msg)
	m.isFed = true
}

// usedWrites returns the number of write requests issued within the rolling
// budget window ending at now, dropping expired entries.
func (m *DomainManager) usedWrites(now time.Time) int {
	cutoff := now.Add(-m.opts.WriteBudgetWindow)
	i := 0
	for i < len(m.writeTimes) && !m.writeTimes[i].After(cutoff) {
		i++
	}
	if i > 0 {
		m.writeTimes = append(m.writeTimes[:0], m.writeTimes[i:]...)
	}
	return len(m.writeTimes)
}

// budgetFreeAt returns the time at which n additional writes fit within the
// rolling budget window, or the zero time if they already fit.
func (m *DomainManager) budgetFreeAt(now time.Time, n int) time.Time {
	m.usedWrites(now)
	if len(m.writeTimes)+n <= m.opts.WriteBudget {
		return time.Time{}
	}
	needToLeave := len(m.writeTimes) + n - m.opts.WriteBudget
	return m.writeTimes[needToLeave-1].Add(m.opts.WriteBudgetWindow)
}

// recordWrites records n write requests at the given time.
func (m *DomainManager) recordWrites(now time.Time, n int) {
	for range n {
		m.writeTimes = append(m.writeTimes, now)
	}
}

// Run initiates the domain manager's record management process.
// It blocks until the provided context is canceled.
func (m *DomainManager) Run(ctx context.Context) {
	m.logger.Info("Started domain manager")
	defer m.logger.Info("Stopped domain manager")

	// Wait for the initial source state before doing anything.
	if m.v4ch != nil {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-m.v4ch:
			if ok {
				m.cachedMessage.IPv4 = msg.IPv4
			} else {
				m.v4ch = nil
			}
		}
	}
	if m.v6ch != nil {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-m.v6ch:
			if ok {
				m.cachedMessage.IPv6 = msg.IPv6
			} else {
				m.v6ch = nil
			}
		}
	}

	m.feed(m.cachedMessage)
	if m.logger.Enabled(slog.LevelInfo) {
		m.logger.Info("Fed source state",
			slog.String("stage", "waiting"),
			tslog.Addr("v4", m.cachedMessage.IPv4),
			tslog.Addr("v6", m.cachedMessage.IPv6),
		)
	}

	// The initial source state is synchronized once the provider state is
	// fetched, without waiting for a change.
	lastChange := time.Now()
	needSync := true
	retryDelay := time.Duration(0)

	for {
		// Fetch the provider state before every sync. A fresh fetch also picks
		// up records that may have been created despite an ambiguous API
		// failure, so retries update them instead of creating duplicates.
		m.logStage(slog.LevelInfo, "fetching", "Fetching records")
		if err := m.keeper.FetchRecords(ctx); err != nil {
			if ctx.Err() != nil {
				m.logStage(slog.LevelInfo, "fetching", "Shutdown while fetching records; abandoning fetch")
				return
			}
			m.logStage(slog.LevelWarn, "fetching", "Failed to fetch records", tslog.Err(err))
			retryDelay = m.nextRetryDelay(retryDelay)
			if !m.waitBeforeRetry(ctx, retryDelay) {
				return
			}
			continue
		}
		m.logStage(slog.LevelInfo, "fetching", "Fetched records")
		retryDelay = 0

		// Unless the initial sync is pending, wait for the next change while
		// idle. This is where the manager spends most of its time.
		if !needSync {
			m.logStage(slog.LevelInfo, "waiting", "Waiting for address changes")
			msg, changed, canceled := m.readMessage(ctx, m.cachedMessage, time.Time{})
			if canceled {
				m.logStage(slog.LevelInfo, "waiting", "Shutdown while waiting for address changes")
				return
			}
			if !changed {
				continue
			}
			m.feed(msg)
			lastChange = time.Now()
		}
		needSync = false

		// Debounce and merge rapid changes. An isolated change only waits
		// QuickDelay; jitter extends the window until the address is quiet.
		msg, at, jittery, canceled := m.settle(ctx, m.cachedMessage, lastChange)
		if canceled {
			m.logStage(slog.LevelInfo, "waiting", "Shutdown while settling address changes")
			return
		}
		m.feed(msg)
		lastChange = at

		// Nothing to write means the records are already converged.
		if m.keeper.PendingWriteCount() == 0 {
			m.logStage(slog.LevelInfo, "writing", "Records already up to date",
				tslog.Addr("v4", m.cachedMessage.IPv4),
				tslog.Addr("v6", m.cachedMessage.IPv6),
			)
			continue
		}

		// Rate-limit writes during a jitter burst. Changes keep being absorbed
		// while the manager waits, so only the latest state is written.
		if !m.waitForBudget(ctx, jittery, lastChange) {
			m.logStage(slog.LevelInfo, "waiting", "Shutdown while waiting for write budget")
			return
		}
		m.feed(m.cachedMessage)
		if m.keeper.PendingWriteCount() == 0 {
			continue
		}

		m.logStage(slog.LevelInfo, "writing", "Writing records",
			tslog.Addr("v4", m.cachedMessage.IPv4),
			tslog.Addr("v6", m.cachedMessage.IPv6),
		)

		// Let an in-flight sync finish on shutdown, but do not wait for it
		// indefinitely. If the grace period expires, the sync is abandoned and
		// the keeper rolls back any partial writes.
		syncCtx, cancelSync := context.WithTimeout(context.WithoutCancel(ctx), m.opts.SyncTimeout)
		guard := context.AfterFunc(ctx, func() {
			time.AfterFunc(m.opts.AbandonDelay, cancelSync)
		})
		err := m.keeper.SyncRecords(syncCtx)
		guard()
		cancelSync()

		m.recordWrites(time.Now(), m.keeper.LastSyncWriteCount())

		if err != nil {
			if ctx.Err() != nil {
				m.logStage(slog.LevelWarn, "writing", "Shutdown interrupted sync; partial writes rolled back", tslog.Err(err))
				return
			}
			m.logStage(slog.LevelWarn, "writing", "Failed to write records", tslog.Err(err))
			retryDelay = m.nextRetryDelay(retryDelay)
			if !m.waitBeforeRetry(ctx, retryDelay) {
				return
			}
			// Refetch before retrying so that any writes that did land are
			// observed rather than blindly repeated.
			needSync = true
			lastChange = time.Now()
			continue
		}

		if ctx.Err() != nil {
			m.logStage(slog.LevelInfo, "writing", "Completed in-flight sync before shutdown")
			return
		}

		m.logStage(slog.LevelInfo, "writing", "Wrote records")
		retryDelay = 0
	}
}

// nextRetryDelay returns the next retry delay, doubling the previous delay up
// to the configured maximum.
func (m *DomainManager) nextRetryDelay(prev time.Duration) time.Duration {
	if prev <= 0 {
		return m.opts.RetryMin
	}
	return min(prev*2, m.opts.RetryMax)
}

// waitBeforeRetry waits for the given delay while absorbing source changes.
// It returns false if the context was canceled.
func (m *DomainManager) waitBeforeRetry(ctx context.Context, delay time.Duration) bool {
	m.logStage(slog.LevelInfo, "waiting", "Waiting to retry", slog.Duration("delay", delay))

	deadline := time.Now().Add(delay)
	cur := m.cachedMessage
	for {
		var changed, canceled bool
		cur, changed, canceled = m.readMessage(ctx, cur, deadline)
		if canceled {
			return false
		}
		if changed {
			m.feed(cur)
		}
		if !time.Now().Before(deadline) {
			return true
		}
	}
}

// settle waits until the source is quiet and returns the latest message.
//
// An isolated change only introduces QuickDelay latency. Once another change
// arrives within the settle window, the address is considered jittery and
// changes are merged until it has been quiet for the full SettleWindow.
// jittery reports whether multiple changes were merged.
func (m *DomainManager) settle(
	ctx context.Context, cur producer.Message, lastChange time.Time,
) (msg producer.Message, changedAt time.Time, jittery, canceled bool) {
	if lastChange.IsZero() {
		lastChange = time.Now()
	}
	deadline := lastChange.Add(m.opts.QuickDelay)
	window := m.opts.SettleWindow

	for {
		var changed, wasCanceled bool
		cur, changed, wasCanceled = m.readMessage(ctx, cur, deadline)
		if wasCanceled {
			return cur, lastChange, jittery, true
		}
		if !changed {
			return cur, lastChange, jittery, false
		}

		now := time.Now()
		if deadline.Sub(lastChange) < window {
			// Still within the quick window; promote to a full settle window.
			jittery = true
		}
		lastChange = now
		deadline = now.Add(window)
		m.feed(cur)
	}
}

// waitForBudget waits until the pending writes fit in the rolling budget
// window, absorbing source changes meanwhile. It returns false if the context
// was canceled.
//
// While a jitter burst is in progress, one round of writes is held back so that
// the final convergence after the burst always fits within the budget. As soon
// as the source has been quiet for the settle window, the reserve is released
// and the sync proceeds, so a stable address always converges promptly.
func (m *DomainManager) waitForBudget(
	ctx context.Context, jittery bool, settledAt time.Time,
) bool {
	for {
		need := m.keeper.PendingWriteCount()
		if need == 0 {
			return true
		}

		now := time.Now()
		used := m.usedWrites(now)
		budget := m.opts.WriteBudget
		reserved := 0
		if jittery {
			reserved = need
		}

		fits := used+need <= budget
		if fits && used+need <= budget-reserved {
			return true
		}

		// If the writes fit within the absolute budget, only wait for the
		// source to go quiet; otherwise wait until older writes leave the
		// window.
		var until time.Time
		if fits {
			until = now.Add(m.opts.SettleWindow)
		} else {
			until = m.budgetFreeAt(now, need)
			// Never let the budget delay convergence indefinitely. Once the
			// address has been quiet for the convergence deadline, allow the
			// write even though the budget is spent.
			if limit := settledAt.Add(m.opts.ConvergenceDeadline); until.After(limit) {
				until = limit
			}
		}
		m.logStage(slog.LevelInfo, "waiting", "Waiting for write budget",
			slog.Time("available_at", until),
			slog.Int("pending", need),
			slog.Int("used", used),
		)

		changed := false
		for {
			var wasCanceled bool
			var msgChanged bool
			m.cachedMessage, msgChanged, wasCanceled = m.readMessage(ctx, m.cachedMessage, until)
			if wasCanceled {
				return false
			}
			if msgChanged {
				changed = true
				m.feed(m.cachedMessage)
			}
			if !time.Now().Before(until) {
				break
			}
		}

		if changed {
			// The address changed while waiting; re-settle instead of writing
			// a state that may already be stale.
			msg, _, wasJittery, wasCanceled := m.settle(ctx, m.cachedMessage, time.Now())
			if wasCanceled {
				return false
			}
			m.feed(msg)
			jittery = jittery || wasJittery
			continue
		}

		if fits {
			// The source is quiet and the sync fits within the absolute
			// budget, so release the reserve and converge now.
			return true
		}
		if !time.Now().Before(until) {
			// The convergence deadline was reached; overdraw the budget rather
			// than leave the records stale.
			m.logStage(slog.LevelWarn, "writing", "Write budget exhausted; converging anyway",
				slog.Int("pending", need),
			)
			return true
		}
		// Still over budget; the loop waits for older writes to expire.
	}
}
