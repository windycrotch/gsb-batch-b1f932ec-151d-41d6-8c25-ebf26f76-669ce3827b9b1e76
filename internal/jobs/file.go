package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"Post_Analyzer_Webserver/internal/flock"
	"Post_Analyzer_Webserver/internal/models"
)

// FileStore is a JSON-file implementation of Store.
//
// All state lives in one document (<dataDir>/reanalysis-jobs.json) and
// every operation takes a cross-process advisory lock plus an in-process
// mutex, so two gateway/worker processes on the same file cannot interleave
// updates. Writes are atomic (temp file + rename), which is what makes the
// "running job survives a hard kill" guarantee work: the document on disk
// always reflects the last fully-committed transition, never a torn write.
type FileStore struct {
	path string
	lock string
	mu   sync.Mutex
	// staleThreshold overrides StaleRunningThreshold when non-zero, so
	// deployments (and the stop/restart acceptance test) can tune how
	// quickly a dead worker's running job is requeued.
	staleThreshold time.Duration
}

// SetStaleThreshold overrides the recovery threshold. Must be called
// before the store is used by a runner.
func (s *FileStore) SetStaleThreshold(d time.Duration) { s.staleThreshold = d }

func (s *FileStore) threshold() time.Duration {
	if s.staleThreshold > 0 {
		return s.staleThreshold
	}
	return StaleRunningThreshold
}

// fileDocument is the on-disk envelope.
type fileDocument struct {
	Jobs []models.ReanalysisJob `json:"jobs"`
}

// NewFileStore creates the store, seeding an empty document when needed.
func NewFileStore(dataDir string) (*FileStore, error) {
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		return nil, fmt.Errorf("create jobs data directory: %w", err)
	}
	path := filepath.Join(dataDir, "reanalysis-jobs.json")
	lockPath := path + ".lock"
	s := &FileStore{path: path, lock: lockPath}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err := s.persist(&fileDocument{Jobs: []models.ReanalysisJob{}}); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *FileStore) read() (*fileDocument, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return &fileDocument{Jobs: []models.ReanalysisJob{}}, nil
	}
	var doc fileDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse jobs document: %w", err)
	}
	if doc.Jobs == nil {
		doc.Jobs = []models.ReanalysisJob{}
	}
	return &doc, nil
}

// persist writes the document atomically. Caller must hold the lock.
func (s *FileStore) persist(doc *fileDocument) error {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".jobs-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// withLock runs fn under both the in-process mutex and the cross-process
// file lock, re-reading the document fresh from disk each time.
func (s *FileStore) withLock(fn func(doc *fileDocument) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	release, err := flock.Acquire(s.lock)
	if err != nil {
		return fmt.Errorf("acquire jobs lock: %w", err)
	}
	defer func() { _ = release.Release() }()

	doc, err := s.read()
	if err != nil {
		return err
	}
	if err := fn(doc); err != nil {
		return err
	}
	return s.persist(doc)
}

func (s *FileStore) CreateIfAbsent(_ context.Context, job *models.ReanalysisJob) error {
	return s.withLock(func(doc *fileDocument) error {
		for _, existing := range doc.Jobs {
			if existing.RequestID == job.RequestID {
				return ErrDuplicate
			}
			if existing.JobID == job.JobID {
				return ErrDuplicate
			}
		}
		doc.Jobs = append(doc.Jobs, *job)
		return nil
	})
}

func (s *FileStore) Get(_ context.Context, jobID string) (*models.ReanalysisJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.read()
	if err != nil {
		return nil, err
	}
	for i := range doc.Jobs {
		if doc.Jobs[i].JobID == jobID {
			j := doc.Jobs[i]
			return &j, nil
		}
	}
	return nil, ErrNotFound
}

func (s *FileStore) GetByRequestID(_ context.Context, requestID string) (*models.ReanalysisJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.read()
	if err != nil {
		return nil, err
	}
	for i := range doc.Jobs {
		if doc.Jobs[i].RequestID == requestID {
			j := doc.Jobs[i]
			return &j, nil
		}
	}
	return nil, ErrNotFound
}

func (s *FileStore) ClaimNext(_ context.Context) (*models.ReanalysisJob, error) {
	var claimed *models.ReanalysisJob
	err := s.withLock(func(doc *fileDocument) error {
		now := time.Now().UTC()

		// Recovery sweep first: requeue stale running jobs whose worker
		// is presumed dead. Terminal jobs are never touched.
		for i := range doc.Jobs {
			j := &doc.Jobs[i]
			if j.Status != models.JobStatusRunning {
				continue
			}
			lastProgress := j.UpdatedAt
			if lastProgress.IsZero() {
				lastProgress = j.RunningAt
			}
			if now.Sub(lastProgress) > s.threshold() {
				if err := AssertTransition(j.Status, models.JobStatusQueued); err != nil {
					return err
				}
				j.Status = models.JobStatusQueued
				j.RunningAt = time.Time{}
				j.UpdatedAt = now
			}
		}

		// Pick the oldest queued job (FIFO by EnqueuedAt).
		pick := -1
		for i := range doc.Jobs {
			if doc.Jobs[i].Status != models.JobStatusQueued {
				continue
			}
			if pick == -1 || doc.Jobs[i].EnqueuedAt.Before(doc.Jobs[pick].EnqueuedAt) {
				pick = i
			}
		}
		if pick == -1 {
			return nil
		}
		if err := AssertTransition(doc.Jobs[pick].Status, models.JobStatusRunning); err != nil {
			return err
		}
		doc.Jobs[pick].Status = models.JobStatusRunning
		doc.Jobs[pick].Attempt++
		doc.Jobs[pick].RunningAt = now
		doc.Jobs[pick].UpdatedAt = now
		j := doc.Jobs[pick]
		claimed = &j
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

func (s *FileStore) Succeed(_ context.Context, jobID string, result *models.AnalyticsResult) error {
	return s.withLock(func(doc *fileDocument) error {
		for i := range doc.Jobs {
			if doc.Jobs[i].JobID != jobID {
				continue
			}
			if err := AssertTransition(doc.Jobs[i].Status, models.JobStatusSucceeded); err != nil {
				return err
			}
			now := time.Now().UTC()
			doc.Jobs[i].Status = models.JobStatusSucceeded
			doc.Jobs[i].Result = result
			doc.Jobs[i].Error = ""
			doc.Jobs[i].FinishedAt = now
			doc.Jobs[i].UpdatedAt = now
			return nil
		}
		return ErrNotFound
	})
}

func (s *FileStore) Fail(_ context.Context, jobID, reason string) error {
	return s.withLock(func(doc *fileDocument) error {
		for i := range doc.Jobs {
			if doc.Jobs[i].JobID != jobID {
				continue
			}
			if err := AssertTransition(doc.Jobs[i].Status, models.JobStatusFailed); err != nil {
				return err
			}
			now := time.Now().UTC()
			doc.Jobs[i].Status = models.JobStatusFailed
			doc.Jobs[i].Error = reason
			doc.Jobs[i].FinishedAt = now
			doc.Jobs[i].UpdatedAt = now
			return nil
		}
		return ErrNotFound
	})
}

func (s *FileStore) Heartbeat(_ context.Context, jobID string) error {
	return s.withLock(func(doc *fileDocument) error {
		for i := range doc.Jobs {
			if doc.Jobs[i].JobID != jobID {
				continue
			}
			if doc.Jobs[i].Status != models.JobStatusRunning {
				return nil // job moved on; heartbeat is a no-op
			}
			doc.Jobs[i].UpdatedAt = time.Now().UTC()
			return nil
		}
		return ErrNotFound
	})
}

func (s *FileStore) List(_ context.Context, limit int) ([]models.ReanalysisJob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	doc, err := s.read()
	if err != nil {
		return nil, err
	}
	jobs := make([]models.ReanalysisJob, len(doc.Jobs))
	copy(jobs, doc.Jobs)
	sort.Slice(jobs, func(i, j int) bool {
		return jobs[i].EnqueuedAt.After(jobs[j].EnqueuedAt)
	})
	if limit > 0 && len(jobs) > limit {
		jobs = jobs[:limit]
	}
	return jobs, nil
}

func (s *FileStore) Close() error { return nil }

// IsNotFound lets callers classify store errors without importing the
// package's sentinel under an alias.
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }
