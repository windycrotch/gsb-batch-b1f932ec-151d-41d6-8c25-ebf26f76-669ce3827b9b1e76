package handlers

import (
	"context"
	"time"

	"github.com/torrin-app/torrin/shared/jobs"
)

func (r *conv80609Repo) Readmit(_ context.Context, id string, maxConcurrent, maxQueued int, budgetCap int64) (jobs.Admission, *jobs.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	job, ok := r.rows[id]
	if !ok {
		return "", nil, jobs.ErrNotFound
	}
	if job.Status != jobs.StatusFailed && job.Status != jobs.StatusEvicted && job.Status != jobs.StatusComplete {
		return jobs.AdmissionExisting, conv80609Copy(job), nil
	}
	for _, existing := range r.rows {
		if existing.ID == job.ID {
			continue
		}
		if existing.UserID == job.UserID && conv80609EqualHash(existing.InfoHash, job.InfoHash) &&
			existing.Status != jobs.StatusFailed && existing.Status != jobs.StatusEvicted {
			*job = *conv80609Copy(existing)
			return jobs.AdmissionExisting, conv80609Copy(job), nil
		}
	}
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	queued, inflight, sameHashActive := 0, 0, false
	for _, existing := range r.rows {
		if existing.ID == job.ID {
			continue
		}
		if existing.UserID == job.UserID && existing.Status == jobs.StatusQueued {
			queued++
		}
		if existing.UserID == job.UserID && !existing.Seed && convConsumesSlot(existing.Status) {
			inflight++
		}
		if !existing.Seed && conv80609EqualHash(existing.InfoHash, job.InfoHash) && convConsumesSlot(existing.Status) {
			sameHashActive = true
		}
	}
	mustQueue := queued > 0 || inflight >= maxConcurrent || sameHashActive
	if job.BudgetGated {
		mustQueue = mustQueue || budgetCap-r.budgetUsedLocked() < 1_000_000_000
	}
	if mustQueue && maxQueued > 0 && queued >= maxQueued {
		return "", nil, jobs.ErrQueueFull
	}
	if mustQueue {
		job.Status = jobs.StatusQueued
	} else {
		job.Status = jobs.StatusPending
	}
	job.Error, job.Node, job.Progress, job.Speed = "", "", 0, 0
	now := time.Now().UTC()
	job.CreatedAt, job.UpdatedAt = now, now
	r.rows[id] = conv80609Copy(job)
	return mapConvDisposition(job.Status), conv80609Copy(job), nil
}

func conv80609Lower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
