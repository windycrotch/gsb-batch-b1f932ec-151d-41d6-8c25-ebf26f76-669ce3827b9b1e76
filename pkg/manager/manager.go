// Package manager provides definition of manager
package manager

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"sync/atomic"
	"time"

	"github.com/davecgh/go-spew/spew"
	"github.com/sirupsen/logrus"

	"github.com/sjtug/lug/pkg/config"
	"github.com/sjtug/lug/pkg/worker"
)

const (
	// SigStart is a signal sent to control channel of manager which starts sync of all container
	SigStart = iota
	// SigStop is a signal sent to control channel of manager which stops sync of all container
	SigStop
	// SigExit is a signal sent to control channel of manager which exits manager run loop
	SigExit
	// ExitFinish is a signal from finish channel of manager indicating exit finished
	ExitFinish
	// StopFinish is a signal from finish channel of manager indicating stopping job finished
	StopFinish
	// StartFinish is a signal from finish channel of manager indicating starting job finished
	StartFinish
)

const (
	// monitorInterval is the period at which the manager re-checks in-flight
	// workers and refills the pending queue once a sync has finished.
	monitorInterval = 50 * time.Millisecond
	// exitPollInterval is the period at which the manager re-checks in-flight
	// workers while waiting for them to finish during shutdown.
	exitPollInterval = 10 * time.Millisecond
	// defaultRepoInterval is used when a repo has no "interval" configured:
	// it is triggered once a year, which matches the historical behaviour.
	defaultRepoInterval = 31536000 * time.Second
	// minimumRepoInterval is the smallest effective interval a repo may have.
	minimumRepoInterval = 1 * time.Second
)

// pendingItem is a worker waiting for a free slot, ordered by due time.
type pendingItem struct {
	workerIdx int
	due       time.Time
}

// Manager holds worker instances
type Manager struct {
	config                *config.Config
	workers               []worker.Worker
	workersLastInvokeTime map[string]time.Time
	controlChan           chan int
	finishChan            chan int
	running               atomic.Bool
	// pendingQueue holds workers that are due but cannot run yet because
	// the concurrency limit has been reached. Items are ordered by due time
	// (earliest due first) so that they are dispatched fairly.
	pendingQueue []pendingItem
	// queued records the indices currently present in pendingQueue, used to
	// avoid enqueueing the same worker twice.
	queued map[int]bool
	// inFlight records the indices of workers that have been triggered and
	// have not reported idle again yet.
	inFlight map[int]bool
	logger   *logrus.Entry
}

// Status holds the status of a manager and its workers
// WorkerStatus: key = worker's name, value = worker's status
type Status struct {
	Running      bool
	WorkerStatus map[string]worker.Status
}

type WorkerCheckPoint struct {
	LastInvokeTime time.Time  `json:"last_invoke_time"`
	LastFinished   *time.Time `json:"last_finished,omitempty"`
	Result         *bool      `json:"result,omitempty"`
}

type CheckPoint struct {
	WorkerInfo map[string]WorkerCheckPoint `json:"worker_info"`
}

// fromCheckpoint laods last invoke time from json
func fromCheckpoint(checkpointFile string) (*CheckPoint, error) {
	jsonFile, err := os.Open(checkpointFile)
	if err != nil {
		return nil, err
	}
	defer func() { _ = jsonFile.Close() }()

	data, err := io.ReadAll(jsonFile)
	if err != nil {
		return nil, err
	}

	var checkpoint CheckPoint

	err = json.Unmarshal(data, &checkpoint)
	if err != nil {
		return nil, err
	}

	return &checkpoint, nil
}

func workerFromCheckpoint(repoConfig config.RepoConfig, checkpoint *CheckPoint, name string, lastInvokeTime time.Time) (worker.Worker, error) {
	if checkpoint == nil {
		return worker.NewWorker(repoConfig, lastInvokeTime, true)
	}
	info, ok := checkpoint.WorkerInfo[name]
	if !ok {
		return worker.NewWorker(repoConfig, lastInvokeTime, true)
	}

	result := true
	if info.Result != nil {
		result = *info.Result
	}
	lastFinished := lastInvokeTime
	if info.LastFinished != nil {
		lastFinished = *info.LastFinished
	}
	return worker.NewWorker(repoConfig, lastFinished, result)
}

// NewManager creates a new manager with attached workers from config
func NewManager(config *config.Config) (*Manager, error) {
	logger := logrus.WithField("manager", "")
	checkpoint, err := fromCheckpoint(config.Checkpoint)
	workersLastInvokeTime := make(map[string]time.Time)
	if err != nil {
		logger.Info("failed to parse checkpoint file")
	} else {
		for name, info := range checkpoint.WorkerInfo {
			workersLastInvokeTime[name] = info.LastInvokeTime
		}
	}
	newManager := Manager{
		config:                config,
		workers:               []worker.Worker{},
		workersLastInvokeTime: workersLastInvokeTime,
		controlChan:           make(chan int),
		finishChan:            make(chan int),
		pendingQueue:          []pendingItem{},
		queued:                map[int]bool{},
		inFlight:              map[int]bool{},
		logger:                logger,
	}
	newManager.running.Store(true)
	for _, repoConfig := range config.Repos {
		if disabled, ok := repoConfig["disabled"].(bool); ok && disabled {
			continue
		}
		name, _ := repoConfig["name"].(string)
		if _, ok := newManager.workersLastInvokeTime[name]; !ok {
			newManager.workersLastInvokeTime[name] = time.Now().AddDate(-1, 0, 0)
		}
		w, err := workerFromCheckpoint(repoConfig, checkpoint, name, newManager.workersLastInvokeTime[name])
		if err != nil {
			return nil, err
		}
		newManager.workers = append(newManager.workers, w)
	}
	return &newManager, nil
}

func (m *Manager) checkpoint() error {
	if m.config.Checkpoint == "" {
		return nil
	}
	ckptObj := &CheckPoint{WorkerInfo: make(map[string]WorkerCheckPoint)}
	for _, w := range m.workers {
		name := w.GetConfig()["name"].(string)
		status := w.GetStatus()
		lastInvokeTime, ok := m.workersLastInvokeTime[name]
		if !ok {
			lastInvokeTime = time.Now().AddDate(-1, 0, 0)
		}

		result := status.Result
		lastFinished := status.LastFinished
		ckptObj.WorkerInfo[name] = WorkerCheckPoint{
			LastInvokeTime: lastInvokeTime,
			Result:         &result,
			LastFinished:   &lastFinished,
		}
	}

	file, err := json.MarshalIndent(ckptObj, "", "  ")
	if err != nil {
		return err
	}
	ckpt := fmt.Sprintf("%s.tmp", m.config.Checkpoint)
	err = os.WriteFile(ckpt, file, 0644)
	if err != nil {
		return err
	}
	err = os.Rename(ckpt, m.config.Checkpoint)
	if err != nil {
		return err
	}
	return nil
}

func (m *Manager) checkpointOrLog() {
	if err := m.checkpoint(); err != nil {
		m.logger.WithFields(logrus.Fields{
			"event": "checkpoint_failed",
			"error": err,
		}).Error("Failed to checkpoint")
	}
}

// workerName returns the configured name of the worker at idx.
func (m *Manager) workerName(idx int) string {
	name, _ := m.workers[idx].GetConfig()["name"].(string)
	return name
}

// repoInterval returns the sync interval configured for a repo. It is floored
// at minimumRepoInterval so a repo configured with interval 0 (or a tiny value)
// cannot become permanently due and busy-loop against the monitor ticker.
func repoInterval(cfg config.RepoConfig) time.Duration {
	raw, ok := cfg["interval"]
	if !ok {
		return defaultRepoInterval
	}
	var d time.Duration
	switch v := raw.(type) {
	case int:
		d = time.Duration(v) * time.Second
	case int64:
		d = time.Duration(v) * time.Second
	case float64:
		d = time.Duration(v * float64(time.Second))
	default:
		return defaultRepoInterval
	}
	if d < minimumRepoInterval {
		return minimumRepoInterval
	}
	return d
}

// enqueue adds a worker to the pending queue, keeping it sorted by due time.
// Workers already queued are never added twice.
func (m *Manager) enqueue(idx int, due time.Time) {
	if m.queued[idx] || m.inFlight[idx] {
		return
	}
	pos := sort.Search(len(m.pendingQueue), func(i int) bool {
		return m.pendingQueue[i].due.After(due)
	})
	m.pendingQueue = append(m.pendingQueue, pendingItem{})
	copy(m.pendingQueue[pos+1:], m.pendingQueue[pos:])
	m.pendingQueue[pos] = pendingItem{workerIdx: idx, due: due}
	m.queued[idx] = true
}

// popPending removes and returns the earliest-due item from the pending queue.
func (m *Manager) popPending() (pendingItem, bool) {
	if len(m.pendingQueue) == 0 {
		return pendingItem{}, false
	}
	item := m.pendingQueue[0]
	m.pendingQueue = m.pendingQueue[1:]
	delete(m.queued, item.workerIdx)
	return item, true
}

// scanDue enqueues every worker whose interval has elapsed. It only considers
// workers that are neither running nor already queued, so a worker is never
// triggered twice concurrently.
func (m *Manager) scanDue() {
	now := time.Now()
	added := false
	for i, w := range m.workers {
		if m.inFlight[i] || m.queued[i] {
			continue
		}
		wStatus := w.GetStatus()
		if !wStatus.Idle {
			// A worker that is not idle is already syncing; it will be
			// picked up again after it reports idle.
			continue
		}
		wConfig := w.GetConfig()
		name := m.workerName(i)
		lastInvokeTime, ok := m.workersLastInvokeTime[name]
		if !ok {
			lastInvokeTime = now.AddDate(-1, 0, 0)
			m.workersLastInvokeTime[name] = lastInvokeTime
		}
		interval := repoInterval(wConfig)
		due := lastInvokeTime.Add(interval)
		if now.Before(due) {
			continue
		}
		m.logger.WithFields(logrus.Fields{
			"event":              "trigger_pending",
			"target_worker_name": name,
			"target_worker_due":  due,
		}).Infof("Interval of w %s elapsed, send it to pendingQueue", name)
		m.enqueue(i, due)
		added = true
	}
	dispatched := m.dispatch()
	if added || dispatched {
		// Persist the updated last-invoke times as soon as work is dispatched.
		// This keeps the checkpoint close to the real scheduling state so a
		// restart neither re-syncs immediately nor waits for a full interval.
		m.checkpointOrLog()
	}
}

// dispatch starts queued workers while there is free capacity. It is the only
// place that triggers syncs, which guarantees that at most ConcurrentLimit
// workers are syncing at any given moment. It reports whether anything was
// started so callers can persist the updated invoke times.
func (m *Manager) dispatch() bool {
	if !m.running.Load() {
		return false
	}
	started := false
	for len(m.inFlight) < m.config.ConcurrentLimit && len(m.pendingQueue) > 0 {
		item, ok := m.popPending()
		if !ok {
			break
		}
		idx := item.workerIdx
		if m.inFlight[idx] {
			continue
		}
		w := m.workers[idx]
		name := m.workerName(idx)
		m.logger.WithFields(logrus.Fields{
			"event":              "trigger_sync",
			"target_worker_name": name,
			"pending_queue":      spew.Sprint(m.pendingQueue),
		}).Infof("trigger sync for worker %s from pendingQueue", name)
		m.workersLastInvokeTime[name] = time.Now()
		m.inFlight[idx] = true
		w.TriggerSync()
		started = true
	}
	return started
}

// refreshInFlight releases workers that have reported idle, returning whether
// any worker finished since the last refresh.
func (m *Manager) refreshInFlight() bool {
	released := false
	for idx := range m.inFlight {
		if m.workers[idx].GetStatus().Idle {
			delete(m.inFlight, idx)
			released = true
		}
	}
	return released
}

// maintain releases finished workers and refills the pending queue. It runs
// regardless of the running state so bookkeeping stays accurate while stopped.
func (m *Manager) maintain() {
	if m.refreshInFlight() {
		m.checkpointOrLog()
	}
	if m.running.Load() {
		if m.dispatch() {
			m.checkpointOrLog()
		}
	}
}

// waitInFlight blocks until every worker that was triggered has reported idle.
// It is used on exit so that checkpointing and process shutdown happen only
// after in-flight syncs have completed.
func (m *Manager) waitInFlight() {
	for len(m.inFlight) > 0 {
		m.refreshInFlight()
		if len(m.inFlight) > 0 {
			time.Sleep(exitPollInterval)
		}
	}
}

// Run will block current routine
func (m *Manager) Run() {
	m.logger.Debugf("%p", m)
	for _, w := range m.workers {
		m.logger.WithFields(logrus.Fields{
			"event":         "call_runsync",
			"target_worker": w.GetConfig()["name"],
		}).Debugf("Calling RunSync() to w %s", w.GetConfig()["name"])
		go w.RunSync()
	}

	var scanTicker *time.Ticker
	var scanC <-chan time.Time
	if m.config.Interval > 0 {
		scanTicker = time.NewTicker(time.Duration(m.config.Interval) * time.Second)
		defer scanTicker.Stop()
		scanC = scanTicker.C
	}
	monitorTicker := time.NewTicker(monitorInterval)
	defer monitorTicker.Stop()

	// Trigger everything that is already due at startup, respecting the limit.
	m.scanDue()

	for {
		select {
		case <-scanC:
			if m.running.Load() {
				m.logger.WithField("event", "poll_start").Info("Start polling workers")
				m.scanDue()
				m.logger.WithField("event", "poll_end").Info("Stop polling workers")
			}
		case <-monitorTicker.C:
			m.maintain()
		case sig, ok := <-m.controlChan:
			if !ok {
				m.logger.WithField("event", "control_channel_closed").Fatal("Control channel is closed!")
				continue
			}
			switch sig {
			default:
				m.logger.WithField("event", "unrecognized_control_signal").
					Warningf("Unrecognized Control Signal: %d", sig)
			case SigStart:
				m.running.Store(true)
				m.finishChan <- StartFinish
				// Immediately pick up anything that became due while stopped.
				m.scanDue()
			case SigStop:
				// Stop dispatching new syncs but let in-flight ones finish.
				m.running.Store(false)
				m.finishChan <- StopFinish
			case SigExit:
				m.logger.WithField("event", "exit_control_signal").Info("Exiting...")
				m.running.Store(false)
				// Wait for in-flight syncs before persisting the checkpoint.
				m.waitInFlight()
				m.checkpointOrLog()
				m.logger.WithField("event", "send_exit_finish").Debug("Sending ExitFinish...")
				m.finishChan <- ExitFinish
				m.logger.WithField("event", "senf_exit_finish_end").Debug("Finished sending ExitFinish...")
				return
			}
		}
	}
}

func (m *Manager) expectChanVal(ch chan int, expected int) {
	exitMsg, ok := <-ch
	if ok {
		switch exitMsg {
		default:
			m.logger.WithFields(logrus.Fields{
				"event":        "unexpected_control_message",
				"expected_msg": expected,
				"received_msg": exitMsg,
			}).Fatalf("Unrecognized Msg: %d, expected %d", exitMsg, expected)
		case expected:
			m.logger.WithFields(logrus.Fields{
				"event":        "finish_receive_control_message",
				"expected_msg": expected,
				"received_msg": expected,
			}).Infof("Finished reading %d", expected)
		}
	} else {
		m.logger.WithField("event", "control_channel_closed").Fatalf("Channel has been closed, expected %d", expected)
	}
}

// Start polling, block until finish(may take several seconds)
func (m *Manager) Start() {
	m.controlChan <- SigStart
	m.expectChanVal(m.finishChan, StartFinish)
}

// Stop polling, block until finish(may take several seconds)
func (m *Manager) Stop() {
	m.controlChan <- SigStop
	m.expectChanVal(m.finishChan, StopFinish)
}

// Exit polling, block until finish(may take several seconds)
func (m *Manager) Exit() {
	m.Stop()
	m.controlChan <- SigExit
	m.expectChanVal(m.finishChan, ExitFinish)
}

// GetStatus gets status of Manager
func (m *Manager) GetStatus() *Status {
	status := Status{
		Running:      m.running.Load(),
		WorkerStatus: make(map[string]worker.Status),
	}
	for _, w := range m.workers {
		wConfig := w.GetConfig()
		wStatus := w.GetStatus()
		if hidden, ok := wConfig["hidden"].(bool); !(ok && hidden) {
			status.WorkerStatus[wConfig["name"].(string)] = wStatus
		}
	}
	return &status
}
