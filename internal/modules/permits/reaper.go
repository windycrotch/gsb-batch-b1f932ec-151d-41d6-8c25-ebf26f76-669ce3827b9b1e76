package permits

import (
	"context"
	"log/slog"
	"time"
)

/*
DefaultReaperInterval is how often expired leases are reclaimed. It bounds how long a crashed
caller's slots stay occupied: a permit becomes reclaimable at expires_at and is returned at the
next sweep, so well within the "new request gets capacity within a second of recovery" target.
*/
const DefaultReaperInterval = 250 * time.Millisecond

/*
LeaseReaper periodically moves expired active permits to expired and gives their capacity back.

Why a sweeper rather than relying on Redis key TTL: letting the permit key expire would leave the
usage counters counting a permit that no longer exists, so capacity stays "used" until a human
clears it. The reaper performs the same state transition as a release - status active -> expired
plus counter decrement - through the repository's atomic path, so it cannot double-free against a
concurrent release and never touches a permit that was renewed before its lease ran out.

One reaper per Gatekeeper instance is enough: every instance shares the same Redis state and the
transition is idempotent, so overlapping sweeps simply reclaim different permits.
*/
type LeaseReaper struct {
	repo     PermitRepository
	now      func() time.Time
	interval time.Duration
	log      *slog.Logger
}

func NewLeaseReaper(repo PermitRepository, log *slog.Logger, interval time.Duration) *LeaseReaper {
	if interval <= 0 {
		interval = DefaultReaperInterval
	}
	if log == nil {
		log = slog.Default()
	}

	return &LeaseReaper{
		repo:     repo,
		now:      time.Now,
		interval: interval,
		log:      log,
	}
}

/*
Start runs sweeps on a fixed ticker until ctx is cancelled. The goroutine exits on the first
cancelled tick, so graceful shutdown stops reclaiming without leaking a goroutine.
*/
func (r *LeaseReaper) Start(ctx context.Context) {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			r.log.Info("Lease reaper stopped")
			return
		case <-ticker.C:
			r.RunOnce(ctx)
		}
	}
}

/*
RunOnce performs one sweep. A failure is logged, not fatal: the next tick retries, and failing
closed keeps the existing (possibly over-counted) capacity instead of corrupting it.
Also exposed directly so tests can reclaim deterministically without waiting for the ticker.
*/
func (r *LeaseReaper) RunOnce(ctx context.Context) int {
	reclaimed, err := r.repo.removeExpiredPermits(ctx, r.now())
	if err != nil {
		if ctx.Err() == nil {
			r.log.Error("Lease reaper sweep failed", "error", err)
		}

		return 0
	}
	if reclaimed > 0 {
		r.log.Info("Reclaimed expired permits", "count", reclaimed)
	}

	return reclaimed
}
