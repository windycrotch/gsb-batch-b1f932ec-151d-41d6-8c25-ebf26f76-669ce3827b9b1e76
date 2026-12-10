package powerjob

import (
	"container/list"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
)

// Config configures a Manager. Zero values are replaced by the package
// defaults in New.
type Config struct {
	// Executor performs the actual BMC interaction for each job. Required for
	// real operation; a failing default is used when nil so mis-wired
	// managers fail loudly per job instead of panicking.
	Executor Executor
	// MaxCompleted is the maximum number of terminal job records retained in
	// memory. Oldest completed records are evicted by completion time.
	MaxCompleted int
	// DrainTimeout bounds the graceful drain wait in Shutdown before
	// in-flight execution contexts are cancelled.
	DrainTimeout time.Duration
	// Winddown is how long Shutdown waits after cancelling execution contexts
	// for workers to return before force-terminalizing records.
	Winddown time.Duration
	// DispatchTimeout bounds a single non-confirmed job execution.
	DispatchTimeout time.Duration
	// Journal is an optional durable journal. When nil and JournalPath is set,
	// a FileJournal is opened at JournalPath. When both are empty the manager
	// is purely in-memory.
	Journal Journal
	// JournalPath is the JSONL journal file path.
	JournalPath string
	// Now is injectable for tests.
	Now func() time.Time
	// IDGenerator is injectable for tests.
	IDGenerator func() string
}

// Stats is a point-in-time count of manager records.
type Stats struct {
	// Jobs is the number of job records currently resident (active + retained
	// terminal).
	Jobs int `json:"jobs"`
	// Queued is the number of jobs waiting in per-target queues.
	Queued int `json:"queued"`
	// Running is the number of jobs currently executing.
	Running int `json:"running"`
	// Succeeded/Failed/Unconfirmed count resident terminal jobs by state.
	Succeeded   int `json:"succeeded"`
	Failed      int `json:"failed"`
	Unconfirmed int `json:"unconfirmed"`
	// CompletedRecords is the number of terminal records in the LRU retention
	// list (always <= MaxCompleted).
	CompletedRecords int `json:"completedRecords"`
	// MaxCompleted is the configured retention cap.
	MaxCompleted int `json:"maxCompleted"`
	// EvictedIDs is the number of identifiers known to have been evicted.
	EvictedIDs int `json:"evictedIds"`
	// ShuttingDown reports whether Shutdown has started accepting no new jobs.
	ShuttingDown bool `json:"shuttingDown"`
}

// jobState is the mutable internal record. All field access is guarded by
// Manager.mu; JobView snapshots are handed to callers.
type jobState struct {
	view JobView
	req  Request
	done chan struct{}
}

// targetQueue is the FIFO queue for one target key. A single runner goroutine
// drains it; at most one job per target is ever executed at a time.
type targetQueue struct {
	key     string
	pending []*jobState
	runner  bool
}

// Manager is the job registry and per-target serial scheduler. It is safe for
// concurrent use.
type Manager struct {
	cfg     Config
	exec    Executor
	journal Journal

	rootCtx    context.Context
	cancelRoot context.CancelFunc

	mu        sync.Mutex
	jobs      map[string]*jobState
	idemp     map[string]string // scoped idempotency index -> job ID
	expired   map[string]struct{}
	queues    map[string]*targetQueue
	completed *list.List // front = oldest completed, back = newest

	wg sync.WaitGroup

	shutting     bool
	shutdownOnce sync.Once
}

// New builds a Manager with the given configuration and performs journal
// recovery.
func New(cfg Config) *Manager {
	if cfg.MaxCompleted <= 0 {
		cfg.MaxCompleted = DefaultMaxCompletedRecords
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = DefaultDrainTimeout
	}
	if cfg.Winddown <= 0 {
		cfg.Winddown = DefaultWinddown
	}
	if cfg.DispatchTimeout <= 0 {
		cfg.DispatchTimeout = DefaultDispatchTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.IDGenerator == nil {
		cfg.IDGenerator = defaultJobID
	}
	exec := cfg.Executor
	if exec == nil {
		exec = ExecutorFunc(func(context.Context, Request) (*Result, error) {
			return nil, errors.New("powerjob: no executor configured")
		})
	}
	journal := cfg.Journal
	if journal == nil && cfg.JournalPath != "" {
		if j, err := NewFileJournal(cfg.JournalPath); err != nil {
			log.Error().Err(err).Str("path", cfg.JournalPath).Msg("powerjob: could not open job journal; running without durability")
			journal = nopJournal{}
		} else {
			journal = j
		}
	}
	if journal == nil {
		journal = nopJournal{}
	}

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	m := &Manager{
		cfg:        cfg,
		exec:       exec,
		journal:    journal,
		rootCtx:    rootCtx,
		cancelRoot: cancelRoot,
		jobs:       make(map[string]*jobState),
		idemp:      make(map[string]string),
		expired:    make(map[string]struct{}),
		queues:     make(map[string]*targetQueue),
		completed:  list.New(),
	}
	m.recoverFromJournal()
	return m
}

func defaultJobID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("job_%d", time.Now().UnixNano())
	}
	return "job_" + hex.EncodeToString(b[:])
}

// idempIndexKey scopes an idempotency key to a target: the same key used for
// two different machines is two independent jobs, while retries for the same
// machine collapse.
func idempIndexKey(targetKey, key string) string {
	return targetKey + "\x00idemp\x00" + strings.TrimSpace(key)
}

// Submit validates and accepts a job. When req.IdempotencyKey is set and the
// same (target, key) was already accepted, the existing job view is returned
// with replayed=true and no new BMC dispatch is scheduled.
//
// Submission is O(1) map/queue work and never performs BMC I/O, so the
// acceptance path meets the tight latency budgets.
func (m *Manager) Submit(_ context.Context, req Request) (view JobView, replayed bool, err error) {
	if err := req.Validate(); err != nil {
		return JobView{}, false, err
	}
	idemKey := ""
	if k := strings.TrimSpace(req.IdempotencyKey); k != "" {
		idemKey = idempIndexKey(req.Target.Key(), k)
	}

	m.mu.Lock()
	if m.shutting {
		m.mu.Unlock()
		return JobView{}, false, ErrShuttingDown
	}
	if idemKey != "" {
		if id, ok := m.idemp[idemKey]; ok {
			if js, exists := m.jobs[id]; exists {
				v := js.snapshotLocked()
				m.mu.Unlock()
				return v, true, nil
			}
			m.mu.Unlock()
			// The job was evicted under the retention cap. Its idempotency
			// record is retained so a retry cannot silently create a new
			// dispatch; callers receive the explicit expired outcome.
			return JobView{}, false, ErrJobExpired
		}
	}

	js := m.newJobLocked(req)
	m.jobs[js.view.ID] = js
	if idemKey != "" {
		m.idemp[idemKey] = js.view.ID
	}
	q := m.queueForLocked(req.Target.Key())
	q.pending = append(q.pending, js)
	startRunner := !q.runner
	if startRunner {
		q.runner = true
		m.wg.Add(1)
	}
	view = js.snapshotLocked()
	m.recordLocked(js, "created")
	m.mu.Unlock()

	if startRunner {
		go m.runQueue(q)
	}
	return view, false, nil
}

// Get returns a snapshot of the job with the given ID.
//   - ErrJobNotFound when the ID is unknown (never accepted / not recovered);
//   - ErrJobExpired when the record was evicted by the retention policy.
func (m *Manager) Get(id string) (JobView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	js, ok := m.jobs[id]
	if !ok {
		if _, expired := m.expired[id]; expired {
			return JobView{}, ErrJobExpired
		}
		return JobView{}, ErrJobNotFound
	}
	return js.snapshotLocked(), nil
}

// Wait blocks until the job reaches a terminal state or ctx is done. It
// always returns the latest snapshot; a non-terminal view with a nil error
// means the job is still running/queued.
func (m *Manager) Wait(ctx context.Context, id string) (JobView, error) {
	m.mu.Lock()
	js, ok := m.jobs[id]
	if !ok {
		m.mu.Unlock()
		return m.Get(id)
	}
	done := js.done
	m.mu.Unlock()

	select {
	case <-done:
		return m.Get(id)
	case <-ctx.Done():
		v, _ := m.Get(id)
		return v, ctx.Err()
	}
}

// Stats returns current registry counters.
func (m *Manager) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Stats{MaxCompleted: m.cfg.MaxCompleted, CompletedRecords: m.completed.Len(), EvictedIDs: len(m.expired), ShuttingDown: m.shutting}
	for _, js := range m.jobs {
		s.Jobs++
		switch js.view.Status {
		case StatusQueued:
			s.Queued++
		case StatusRunning:
			s.Running++
		case StatusSucceeded:
			s.Succeeded++
		case StatusFailed:
			s.Failed++
		case StatusUnconfirmed:
			s.Unconfirmed++
		}
	}
	return s
}

// List returns resident job snapshots newest-first by creation time, limited
// to limit when > 0. Evicted records are not returned.
func (m *Manager) List(limit int) []JobView {
	m.mu.Lock()
	views := make([]JobView, 0, len(m.jobs))
	for _, js := range m.jobs {
		views = append(views, js.snapshotLocked())
	}
	m.mu.Unlock()
	sort.Slice(views, func(i, j int) bool { return views[i].CreatedAt.After(views[j].CreatedAt) })
	if limit > 0 && len(views) > limit {
		views = views[:limit]
	}
	return views
}

// Shutdown stops acceptance and drains (or force-terminalizes) all jobs. It
// is idempotent and returns once the drain window/winddown has elapsed; the
// manager never leaves a non-terminal record after Shutdown returns.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.shutdownOnce.Do(func() { m.runShutdown(ctx) })
	return nil
}

func (m *Manager) runShutdown(ctx context.Context) {
	log.Info().Msg("powerjob manager shutting down; draining power jobs")

	m.mu.Lock()
	m.shutting = true
	// Jobs still sitting in queues were never dispatched to a BMC: give them
	// an explicit terminal state immediately rather than leaving them queued.
	for _, q := range m.queues {
		for _, js := range q.pending {
			m.terminalizeLocked(js, StatusUnconfirmed, ReasonShutdown, CodeShutdown,
				"job was queued when the service stopped and was never dispatched to the BMC", nil)
		}
		q.pending = nil
	}
	m.mu.Unlock()

	wgDone := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(wgDone)
	}()

	drain := m.cfg.DrainTimeout
	if drain <= 0 {
		drain = DefaultDrainTimeout
	}
	drainCtx, cancel := context.WithTimeout(ctx, drain)
	defer cancel()

	select {
	case <-wgDone:
		log.Info().Int("jobs", m.Stats().Jobs).Msg("powerjob drain completed before deadline")
		return
	case <-drainCtx.Done():
		log.Warn().Dur("drain", drain).Msg("powerjob drain deadline reached; finalizing unfinished jobs as unconfirmed")
	}

	// Record the definitive shutdown verdict BEFORE cancelling/racing workers:
	// any job still non-terminal is force-closed as unconfirmed so a worker
	// returning concurrently cannot overwrite the verdict with its own
	// classification. The BMC outcome is unknown and operators must reconcile
	// the machine state; this is the guarantee against dangling
	// "issued but unconfirmed" records.
	m.mu.Lock()
	for _, js := range m.jobs {
		if !js.view.Status.Terminal() {
			m.terminalizeLocked(js, StatusUnconfirmed, ReasonShutdown, CodeShutdown,
				"shutdown deadline elapsed while the job was in flight; BMC outcome is unconfirmed", nil)
		}
	}
	m.mu.Unlock()

	// Cancel execution contexts so context-aware BMC calls abort promptly and
	// their workers wind down; wait briefly for that, but never let a stuck
	// executor delay process exit (the records are already terminal).
	m.cancelRoot()
	wind := time.NewTimer(m.cfg.Winddown)
	select {
	case <-wgDone:
		wind.Stop()
	case <-wind.C:
	}
	log.Info().Msg("powerjob manager shutdown complete; all jobs have terminal states")
}

// Close releases manager resources (root context and journal). It does not
// wait for workers beyond Shutdown's drain; call Shutdown first if a graceful
// drain is required (Close itself performs an idempotent Shutdown).
func (m *Manager) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = m.Shutdown(ctx)
	m.cancelRoot()
	if m.journal != nil {
		return m.journal.Close()
	}
	return nil
}

// queueForLocked returns the queue for key, creating it. Caller holds m.mu.
func (m *Manager) queueForLocked(key string) *targetQueue {
	q, ok := m.queues[key]
	if !ok {
		q = &targetQueue{key: key}
		m.queues[key] = q
	}
	return q
}

// newJobLocked builds an internal record. Caller holds m.mu.
func (m *Manager) newJobLocked(req Request) *jobState {
	now := m.cfg.Now()
	id := m.cfg.IDGenerator()
	v := JobView{
		ID:             id,
		JobID:          id,
		JobIDSnake:     id,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
		BMC:            req.BMC,
		System:         req.System,
		Insecure:       req.Insecure,
		Kind:           req.Kind,
		Operation:      req.Operation,
		ResetType:      req.ResetType,
		Wait:           req.Wait,
		Status:         StatusQueued,
		State:          StatusQueued,
		Attempts:       1,
		CreatedAt:      now,
	}
	return &jobState{view: v, req: req, done: make(chan struct{})}
}

// snapshotLocked returns a value copy of the view. Caller holds m.mu.
func (js *jobState) snapshotLocked() JobView {
	v := js.view
	if js.view.Result != nil {
		r := *js.view.Result
		v.Result = &r
	}
	return v
}

// recordLocked appends a journal record for js. Caller holds m.mu; journal
// writes are serialized by the journal itself.
func (m *Manager) recordLocked(js *jobState, event string) {
	if m.journal == nil {
		return
	}
	rec := JournalRecord{Event: event, View: js.snapshotLocked()}
	if err := m.journal.Append(rec); err != nil {
		log.Warn().Err(err).Str("job", js.view.ID).Msg("powerjob: failed to append journal record")
	}
}

// terminalizeLocked moves js to a terminal state exactly once, closes its
// wait channel, journals the transition, and applies retention. Caller holds
// m.mu.
func (m *Manager) terminalizeLocked(js *jobState, status Status, reason, code, msg string, res *Result) {
	if js.view.Status.Terminal() {
		return
	}
	now := m.cfg.Now()
	js.view.Status = status
	js.view.State = status
	js.view.Reason = reason
	js.view.ErrorCode = code
	js.view.Error = msg
	if res != nil {
		js.view.Result = res
	}
	js.view.CompletedAt = &now
	close(js.done)
	m.recordLocked(js, "transition")
	m.completed.PushBack(js)
	m.enforceRetentionLocked()
}

// enforceRetentionLocked evicts the oldest completed records beyond
// MaxCompleted. Caller holds m.mu.
func (m *Manager) enforceRetentionLocked() {
	for m.completed.Len() > m.cfg.MaxCompleted {
		el := m.completed.Front()
		if el == nil {
			return
		}
		old, ok := el.Value.(*jobState)
		m.completed.Remove(el)
		if !ok {
			continue
		}
		delete(m.jobs, old.view.ID)
		m.expired[old.view.ID] = struct{}{}
		log.Info().
			Str("job", old.view.ID).
			Str("status", string(old.view.Status)).
			Msg("powerjob: evicted oldest completed record beyond retention cap")
	}
}

// runQueue is the single serial worker for one target. It drains the FIFO
// and exits when empty; Submit starts a fresh runner if none is active, so
// there is never a lost wakeup and no idle goroutine remains.
func (m *Manager) runQueue(q *targetQueue) {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		var js *jobState
		if len(q.pending) > 0 {
			js = q.pending[0]
			q.pending = q.pending[1:]
		}
		if js == nil {
			q.runner = false
			m.mu.Unlock()
			return
		}
		if js.view.Status.Terminal() {
			// Shutdown terminalized this queued job out-of-band.
			m.mu.Unlock()
			continue
		}
		m.mu.Unlock()

		m.runJob(js)
	}
}

// runJob executes one job and records its terminal state.
func (m *Manager) runJob(js *jobState) {
	m.mu.Lock()
	if js.view.Status.Terminal() {
		m.mu.Unlock()
		return
	}
	now := m.cfg.Now()
	js.view.Status = StatusRunning
	js.view.State = StatusRunning
	js.view.StartedAt = &now
	m.recordLocked(js, "transition")
	req := js.req
	m.mu.Unlock()

	ctx, cancel := m.execContext(req)
	defer cancel()

	res, err := m.exec.Execute(ctx, req)

	m.mu.Lock()
	defer m.mu.Unlock()
	if js.view.Status.Terminal() {
		// Force-terminalized by Shutdown while the executor was in flight;
		// the shutdown verdict stands.
		return
	}

	var ee *ExecutionError
	if err != nil && errors.As(err, &ee) {
		m.terminalizeLocked(js, ee.Terminal, ee.Reason, ee.Code, ee.Error(), res)
		return
	}
	if err != nil {
		switch {
		case m.rootCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
			// Manager shutdown/Close cancelled the execution root.
			m.terminalizeLocked(js, StatusUnconfirmed, ReasonShutdown, CodeShutdown, err.Error(), res)
		case errors.Is(err, context.DeadlineExceeded):
			// Job-level backstop timeout: the BMC may have received the action.
			m.terminalizeLocked(js, StatusUnconfirmed, ReasonTimeout, CodeTimeout, err.Error(), res)
		default:
			m.terminalizeLocked(js, StatusFailed, ReasonExecutionError, CodeInternal, err.Error(), res)
		}
		return
	}
	m.applyResultLocked(js, res)
}

// execContext derives the execution context from the manager root (so
// Shutdown cancellation reaches every in-flight call) with a job-level
// backstop timeout.
func (m *Manager) execContext(req Request) (context.Context, context.CancelFunc) {
	timeout := m.cfg.DispatchTimeout
	if req.Wait {
		if req.Timeout > 0 {
			timeout = req.Timeout + DefaultConfirmationGrace
		} else {
			// The executor applies the BMC layer's 5-minute confirmation
			// default internally; keep a slightly larger outer backstop.
			timeout = 5*time.Minute + DefaultConfirmationGrace
		}
	}
	return context.WithTimeout(m.rootCtx, timeout)
}

// applyResultLocked maps a successful executor return into a terminal job
// state, honoring the transition confirmation vocabulary. Caller holds m.mu.
func (m *Manager) applyResultLocked(js *jobState, res *Result) {
	if res != nil && res.TransitionStatus != "" {
		switch res.TransitionStatus {
		case "confirmed":
			m.terminalizeLocked(js, StatusSucceeded, "", "", "", res)
		case "timed-out":
			// The reset was issued but confirmation deadline elapsed: the
			// recognizable "timeout unconfirmed" terminal state.
			m.terminalizeLocked(js, StatusUnconfirmed, ReasonConfirmationTimeout, CodeTimeout,
				"power operation was issued but did not reach its target state before the confirmation deadline", res)
		case "unconfirmable":
			m.terminalizeLocked(js, StatusUnconfirmed, ReasonUnconfirmable, CodeTimeout,
				"power operation was issued but its final state could not be confirmed", res)
		default:
			m.terminalizeLocked(js, StatusSucceeded, "", "", "", res)
		}
		return
	}
	// No transition detail: a nil error means the BMC accepted and completed
	// the dispatch (synchronous 2xx/204 path).
	m.terminalizeLocked(js, StatusSucceeded, "", "", "", res)
}

// recoverFromJournal rebuilds resident state from the latest snapshot per job
// and reconciles crash-interrupted (non-terminal) records to unconfirmed.
func (m *Manager) recoverFromJournal() {
	records, err := m.journal.ReadAll()
	if err != nil {
		log.Warn().Err(err).Msg("powerjob: could not read job journal; starting empty")
		return
	}
	if len(records) == 0 {
		return
	}
	latest := make(map[string]JobView)
	firstSeen := make([]string, 0)
	for _, rec := range records {
		if rec.View.ID == "" {
			continue
		}
		if _, seen := latest[rec.View.ID]; !seen {
			firstSeen = append(firstSeen, rec.View.ID)
		}
		latest[rec.View.ID] = rec.View
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Recover terminal records first, ordered by completion time so the LRU
	// list reflects completion order.
	terminal := make([]JobView, 0, len(latest))
	interrupted := make([]JobView, 0)
	for _, id := range firstSeen {
		v := latest[id]
		if v.Status.Terminal() {
			terminal = append(terminal, v)
		} else {
			interrupted = append(interrupted, v)
		}
	}
	sort.Slice(terminal, func(i, j int) bool {
		ti, tj := terminal[i].CompletedAt, terminal[j].CompletedAt
		if ti == nil {
			return false
		}
		if tj == nil {
			return true
		}
		return ti.Before(*tj)
	})

	for _, v := range terminal {
		js := m.recoveredJobLocked(v)
		m.completed.PushBack(js)
	}
	for _, v := range interrupted {
		js := m.recoveredJobLocked(v)
		// A previous process died (or was killed) while the job was
		// queued/running. We never assume success; mark it unconfirmed and
		// persist the reconciliation. terminalizeLocked inserts the record
		// into the LRU list itself.
		m.terminalizeLocked(js, StatusUnconfirmed, ReasonRestartRecovered, CodeRestart,
			"job was non-terminal in the journal at startup; previous process ended before a definitive outcome", nil)
	}
	m.enforceRetentionLocked()
	log.Info().
		Int("recovered", len(terminal)+len(interrupted)).
		Int("reconciledUnconfirmed", len(interrupted)).
		Msg("powerjob: recovered job records from journal")
}

// recoveredJobLocked builds an internal record from a journal snapshot and
// restores the idempotency index. Caller holds m.mu.
func (m *Manager) recoveredJobLocked(v JobView) *jobState {
	v.JobID = v.ID
	v.JobIDSnake = v.ID
	if v.State == "" {
		v.State = v.Status
	}
	js := &jobState{view: v, done: make(chan struct{})}
	m.jobs[v.ID] = js
	if strings.TrimSpace(v.IdempotencyKey) != "" {
		targetKey := Target{BMC: v.BMC, System: v.System}.Key()
		m.idemp[idempIndexKey(targetKey, v.IdempotencyKey)] = v.ID
	}
	return js
}
