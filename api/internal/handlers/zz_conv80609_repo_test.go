package handlers

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/torrin-app/torrin/shared/jobs"
)

// conv80609Repo is a concurrency-safe in-memory Repository that also implements
// the atomicQueue surface SlotTracker uses, mirroring the Postgres admission
// invariants (per-user identity, per-user slots, cross-account same-hash
// exclusion, global budget gate) without a database.
type conv80609Repo struct {
	mu      sync.Mutex
	rows    map[string]*jobs.Job
	order   []string
	seq     int
	budget  int64
	deleted []string
	updates int
}

func newConv80609Repo(budget int64) *conv80609Repo {
	return &conv80609Repo{rows: map[string]*jobs.Job{}, budget: budget}
}

func conv80609Copy(j *jobs.Job) *jobs.Job {
	cp := *j
	if j.Files != nil {
		cp.Files = append([]jobs.File(nil), j.Files...)
	}
	return &cp
}

func (r *conv80609Repo) Create(_ context.Context, j *jobs.Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if j.ID == "" {
		r.seq++
		j.ID = fmt.Sprintf("conv80609-%d", r.seq)
	}
	now := time.Now().UTC()
	j.CreatedAt, j.UpdatedAt = now, now
	stored := conv80609Copy(j)
	r.rows[j.ID] = stored
	r.order = append(r.order, j.ID)
	return nil
}

func (r *conv80609Repo) Update(_ context.Context, j *jobs.Job) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[j.ID]; !ok {
		return jobs.ErrNotFound
	}
	j.UpdatedAt = time.Now().UTC()
	r.rows[j.ID] = conv80609Copy(j)
	r.updates++
	return nil
}

func (r *conv80609Repo) Get(_ context.Context, id string) (*jobs.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.rows[id]
	if !ok {
		return nil, jobs.ErrNotFound
	}
	return conv80609Copy(j), nil
}

func (r *conv80609Repo) GetByInfoHash(_ context.Context, h string) (*jobs.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range r.order {
		j := r.rows[id]
		if conv80609EqualHash(j.InfoHash, h) {
			return conv80609Copy(j), nil
		}
	}
	return nil, jobs.ErrNotFound
}

func (r *conv80609Repo) ListByInfoHash(_ context.Context, h string) ([]*jobs.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*jobs.Job
	for _, id := range r.order {
		j := r.rows[id]
		if conv80609EqualHash(j.InfoHash, h) {
			out = append(out, conv80609Copy(j))
		}
	}
	return out, nil
}

func conv80609EqualHash(a, b string) bool {
	return len(a) == len(b) && conv80609EqFold(a, b)
}

func conv80609EqFold(a, b string) bool {
	for i := 0; i < len(a); i++ {
		x, y := a[i], b[i]
		if x >= 'A' && x <= 'Z' {
			x += 'a' - 'A'
		}
		if y >= 'A' && y <= 'Z' {
			y += 'a' - 'A'
		}
		if x != y {
			return false
		}
	}
	return true
}

func (r *conv80609Repo) NodeForInfoHash(context.Context, string) string { return "" }

func (r *conv80609Repo) ListByUser(_ context.Context, userID string, _ int) ([]*jobs.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*jobs.Job
	for _, id := range r.order {
		if j := r.rows[id]; j.UserID == userID {
			out = append(out, conv80609Copy(j))
		}
	}
	return out, nil
}

func (r *conv80609Repo) ListByUserBefore(context.Context, string, time.Time, string, int) ([]*jobs.Job, error) {
	return nil, nil
}

func (r *conv80609Repo) ListByStatus(_ context.Context, status jobs.Status) ([]*jobs.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*jobs.Job
	for _, id := range r.order {
		if j := r.rows[id]; j.Status == status {
			out = append(out, conv80609Copy(j))
		}
	}
	return out, nil
}

func (r *conv80609Repo) Delete(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[id]; !ok {
		return nil
	}
	delete(r.rows, id)
	r.deleted = append(r.deleted, id)
	return nil
}

func (r *conv80609Repo) ActiveCount(ctx context.Context, userID string) (int, error) {
	return r.DownloadingCount(ctx, userID)
}

func (r *conv80609Repo) DownloadingCount(_ context.Context, userID string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, j := range r.rows {
		if j.UserID == userID && !j.Seed && convConsumesSlot(j.Status) {
			n++
		}
	}
	return n, nil
}

func (r *conv80609Repo) QueuedCount(_ context.Context, userID string) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, j := range r.rows {
		if j.UserID == userID && j.Status == jobs.StatusQueued {
			n++
		}
	}
	return n, nil
}

func (r *conv80609Repo) BudgetUsed(_ context.Context) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.budgetUsedLocked(), nil
}

func (r *conv80609Repo) budgetUsedLocked() int64 {
	var total int64
	for _, j := range r.rows {
		if convBudgetState(j.Status) {
			if j.FileSize > 0 {
				total += j.FileSize
			} else {
				total += 5_000_000_000
			}
		}
	}
	return total
}

func (r *conv80609Repo) RecordView(context.Context, string, string) (bool, error) {
	return false, nil
}

func (r *conv80609Repo) SetProgress(context.Context, string, float64, int64) error { return nil }

func convConsumesSlot(s jobs.Status) bool {
	switch s {
	case jobs.StatusPending, jobs.StatusDownloading, jobs.StatusProcessing, jobs.StatusPublishing:
		return true
	default:
		return false
	}
}

func convBudgetState(s jobs.Status) bool {
	switch s {
	case jobs.StatusPending, jobs.StatusDownloading, jobs.StatusProcessing, jobs.StatusPublishing, jobs.StatusSeeding:
		return true
	default:
		return false
	}
}

func (r *conv80609Repo) snapshot() []*jobs.Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*jobs.Job, 0, len(r.order))
	for _, id := range r.order {
		if j, ok := r.rows[id]; ok {
			out = append(out, conv80609Copy(j))
		}
	}
	return out
}

// Admit mirrors shared/jobs/queue.go decisions under one lock so the handler
// test exercises the real SlotTracker atomic wiring and handler convergence.
func (r *conv80609Repo) Admit(_ context.Context, j *jobs.Job, maxConcurrent, maxQueued int, budgetCap int64) (jobs.Admission, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j.InfoHash = conv80609Lower(j.InfoHash)
	if j.ID == "" {
		r.seq++
		j.ID = fmt.Sprintf("conv80609-%d", r.seq)
	}
	now := time.Now().UTC()
	j.CreatedAt, j.UpdatedAt = now, now

	for _, existing := range r.rows {
		if existing.UserID == j.UserID && !existing.Seed && conv80609EqualHash(existing.InfoHash, j.InfoHash) &&
			existing.Status != jobs.StatusFailed && existing.Status != jobs.StatusEvicted {
			*j = *conv80609Copy(existing)
			return jobs.AdmissionExisting, nil
		}
	}
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	queued, inflight, sameHashActive, budgetQueued := 0, 0, false, false
	for _, existing := range r.rows {
		if existing.ID == j.ID {
			continue
		}
		if existing.UserID == j.UserID && existing.Status == jobs.StatusQueued {
			queued++
		}
		if existing.UserID == j.UserID && !existing.Seed && convConsumesSlot(existing.Status) {
			inflight++
		}
		if !existing.Seed && conv80609EqualHash(existing.InfoHash, j.InfoHash) && convConsumesSlot(existing.Status) {
			sameHashActive = true
		}
		if existing.BudgetGated && existing.Status == jobs.StatusQueued {
			budgetQueued = true
		}
	}
	mustQueue := queued > 0 || inflight >= maxConcurrent || sameHashActive
	if j.BudgetGated {
		mustQueue = mustQueue || budgetQueued || budgetCap-r.budgetUsedLocked() < 1_000_000_000
	}
	if mustQueue {
		if maxQueued > 0 && queued >= maxQueued {
			return "", jobs.ErrQueueFull
		}
		j.Status = jobs.StatusQueued
	} else {
		j.Status = jobs.StatusPending
	}
	r.rows[j.ID] = conv80609Copy(j)
	r.order = append(r.order, j.ID)
	return mapConvDisposition(j.Status), nil
}

func mapConvDisposition(s jobs.Status) jobs.Admission {
	if s == jobs.StatusQueued {
		return jobs.AdmissionQueued
	}
	return jobs.AdmissionAdmitted
}
