package manager

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sjtug/lug/pkg/config"
	"github.com/sjtug/lug/pkg/worker"
)

// fakeWorker is a deterministic, instrumented worker used to exercise the
// manager's admission control without depending on the host shell.
type fakeWorker struct {
	name   string
	cfg    config.RepoConfig
	delay  time.Duration
	fail   bool
	signal chan int

	mu           sync.RWMutex
	idle         bool
	result       bool
	lastFinished time.Time

	// instrumentation
	runs    int64
	starts  int64
	startFn func() // called at the very start of each sync
	state   *fakeState
}

func newFakeWorker(name string, delay time.Duration, fail bool, state *fakeState) *fakeWorker {
	w := &fakeWorker{
		name:         name,
		delay:        delay,
		fail:         fail,
		state:        state,
		signal:       make(chan int),
		idle:         true,
		result:       true,
		lastFinished: time.Now().Add(-time.Hour),
		cfg: config.RepoConfig{
			"type":     "shell_script",
			"name":     name,
			"interval": 3600,
		},
	}
	if state != nil {
		w.startFn = func() {
			state.startsMu.Lock()
			state.starts = append(state.starts, time.Now())
			state.startsMu.Unlock()
		}
	}
	return w
}

func (f *fakeWorker) GetStatus() worker.Status {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return worker.Status{
		Idle:         f.idle,
		Result:       f.result,
		LastFinished: f.lastFinished,
		Stdout:       []string{},
		Stderr:       []string{},
	}
}

func (f *fakeWorker) GetConfig() config.RepoConfig { return f.cfg }

func (f *fakeWorker) TriggerSync() {
	f.mu.Lock()
	f.idle = false
	f.mu.Unlock()
	atomic.AddInt64(&f.starts, 1)
	f.signal <- 1
}

func (f *fakeWorker) RunSync() {
	for {
		<-f.signal
		atomic.AddInt64(&f.runs, 1)
		if f.state != nil {
			f.state.enter()
		}
		if f.startFn != nil {
			f.startFn()
		}
		time.Sleep(f.delay)
		if f.state != nil {
			f.state.leave()
		}

		f.mu.Lock()
		f.idle = true
		if f.fail {
			f.result = false
		} else {
			f.result = true
			f.lastFinished = time.Now()
		}
		f.mu.Unlock()
	}
}

// fakeState collects trigger timestamps and global concurrency across all
// workers of a test.
type fakeState struct {
	startsMu sync.Mutex
	starts   []time.Time

	curRunning  int64
	peakRunning int64
}

func (s *fakeState) enter() {
	cur := atomic.AddInt64(&s.curRunning, 1)
	for {
		peak := atomic.LoadInt64(&s.peakRunning)
		if cur <= peak || atomic.CompareAndSwapInt64(&s.peakRunning, peak, cur) {
			break
		}
	}
}

func (s *fakeState) leave() { atomic.AddInt64(&s.curRunning, -1) }

func (s *fakeState) startTimes() []time.Time {
	s.startsMu.Lock()
	defer s.startsMu.Unlock()
	out := make([]time.Time, len(s.starts))
	copy(out, s.starts)
	return out
}

func testLogger() *logrus.Entry {
	l := logrus.New()
	l.SetOutput(io.Discard)
	return l.WithField("test", "")
}

// newTestManager builds a manager directly around the given fake workers.
func newTestManager(cfg *config.Config, workers []*fakeWorker) *Manager {
	wrapped := make([]worker.Worker, len(workers))
	lastInvoke := map[string]time.Time{}
	for i, w := range workers {
		wrapped[i] = w
		lastInvoke[w.name] = time.Now().Add(-2 * time.Hour)
	}
	m := &Manager{
		config:                cfg,
		workers:               wrapped,
		workersLastInvokeTime: lastInvoke,
		controlChan:           make(chan int),
		finishChan:            make(chan int),
		pendingQueue:          []pendingItem{},
		queued:                map[int]bool{},
		inFlight:              map[int]bool{},
		logger:                testLogger(),
	}
	m.running.Store(true)
	return m
}

func TestManagerRespectsConcurrentLimit(t *testing.T) {
	state := &fakeState{}
	workers := []*fakeWorker{
		newFakeWorker("w1", 300*time.Millisecond, false, state),
		newFakeWorker("w2", 300*time.Millisecond, false, state),
		newFakeWorker("w3", 300*time.Millisecond, false, state),
	}
	cfg := &config.Config{Interval: 100, ConcurrentLimit: 1, Repos: nil}
	m := newTestManager(cfg, workers)

	go m.Run()

	require.Eventually(t, func() bool {
		for _, w := range workers {
			if atomic.LoadInt64(&w.runs) == 0 {
				return false
			}
		}
		return true
	}, 3*time.Second, 20*time.Millisecond, "all workers should eventually run")

	assert.Equal(t, int64(1), atomic.LoadInt64(&state.peakRunning),
		"observed at most one sync running at a time")

	for _, w := range workers {
		assert.Equal(t, int64(1), atomic.LoadInt64(&w.runs), "worker %s ran exactly once", w.name)
	}

	m.Exit()
}

func TestManagerNoDuplicateQueuing(t *testing.T) {
	state := &fakeState{}
	workers := []*fakeWorker{
		newFakeWorker("a", 400*time.Millisecond, false, state),
		newFakeWorker("b", 400*time.Millisecond, false, state),
		newFakeWorker("c", 400*time.Millisecond, false, state),
	}
	// interval 1s means the poll runs repeatedly while items sit queued.
	cfg := &config.Config{Interval: 1, ConcurrentLimit: 1}
	m := newTestManager(cfg, workers)
	go m.Run()

	require.Eventually(t, func() bool {
		for _, w := range workers {
			if atomic.LoadInt64(&w.runs) == 0 {
				return false
			}
		}
		return true
	}, 5*time.Second, 20*time.Millisecond)

	// Give the poller several more ticks; queued workers must not be re-added.
	time.Sleep(2500 * time.Millisecond)
	for _, w := range workers {
		assert.Equal(t, int64(1), atomic.LoadInt64(&w.runs), "worker %s must not run twice", w.name)
	}
	assert.Empty(t, m.pendingQueue)
	m.Exit()
}

func TestManagerStopDoesNotStartNewSyncs(t *testing.T) {
	state := &fakeState{}
	workers := []*fakeWorker{
		newFakeWorker("s1", 200*time.Millisecond, false, state),
		newFakeWorker("s2", 200*time.Millisecond, false, state),
		newFakeWorker("s3", 200*time.Millisecond, false, state),
	}
	cfg := &config.Config{Interval: 100, ConcurrentLimit: 1}
	m := newTestManager(cfg, workers)
	go m.Run()

	require.Eventually(t, func() bool {
		return atomic.LoadInt64(&workers[0].runs)+atomic.LoadInt64(&workers[1].runs)+
			atomic.LoadInt64(&workers[2].runs) >= 1
	}, 2*time.Second, 10*time.Millisecond)

	m.Stop()
	stopAt := time.Now()

	time.Sleep(2 * time.Second)

	for _, ts := range state.startTimes() {
		assert.False(t, ts.After(stopAt.Add(100*time.Millisecond)),
			"a sync started %v after Stop()", ts.Sub(stopAt))
	}
	status := m.GetStatus()
	assert.False(t, status.Running)
	m.Exit()
}

func TestManagerExitWaitsAndCheckpoints(t *testing.T) {
	dir := t.TempDir()
	ckptPath := filepath.Join(dir, "checkpoint.json")

	state := &fakeState{}
	workers := []*fakeWorker{
		newFakeWorker("e1", 700*time.Millisecond, false, state),
		newFakeWorker("e2", 100*time.Millisecond, true, state),
	}
	cfg := &config.Config{Interval: 100, ConcurrentLimit: 1, Checkpoint: ckptPath}
	m := newTestManager(cfg, workers)
	go m.Run()

	require.Eventually(t, func() bool { return atomic.LoadInt64(&workers[0].runs) >= 1 },
		2*time.Second, 10*time.Millisecond)

	start := time.Now()
	m.Exit()
	elapsed := time.Since(start)

	// The in-flight sync must be awaited before Exit returns.
	assert.GreaterOrEqual(t, elapsed, 600*time.Millisecond,
		"Exit() returned before in-flight syncs finished")

	// Checkpoint must exist, parse, and match the pre-exit state.
	ckpt, err := fromCheckpoint(ckptPath)
	require.NoError(t, err)
	require.Len(t, ckpt.WorkerInfo, 2)

	for _, w := range workers {
		info, ok := ckpt.WorkerInfo[w.name]
		require.True(t, ok, "checkpoint missing worker %s", w.name)
		st := w.GetStatus()
		assert.Equal(t, m.workersLastInvokeTime[w.name].UnixNano(), info.LastInvokeTime.UnixNano())
		require.NotNil(t, info.LastFinished)
		assert.Equal(t, st.LastFinished.UnixNano(), info.LastFinished.UnixNano())
		require.NotNil(t, info.Result)
		assert.Equal(t, st.Result, *info.Result)
		assert.True(t, st.Idle, "worker %s should be idle after exit", w.name)
	}

	// The written file must itself be valid JSON (atomic write, no partials).
	raw, err := os.ReadFile(ckptPath)
	require.NoError(t, err)
	var probe map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &probe))
}

func TestManagerCheckpointRestartSemantics(t *testing.T) {
	dir := t.TempDir()
	ckptPath := filepath.Join(dir, "checkpoint.json")

	// Build a checkpoint as if a previous run had just completed.
	finished := time.Now().Add(-30 * time.Second)
	invoked := finished.Add(-time.Minute)
	result := true
	ckpt := CheckPoint{WorkerInfo: map[string]WorkerCheckPoint{
		"fast": {
			LastInvokeTime: invoked,
			LastFinished:   &finished,
			Result:         &result,
		},
	}}
	data, err := json.MarshalIndent(ckpt, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(ckptPath, data, 0644))

	// Restart: a repo with a long interval must NOT be retriggered immediately.
	cfg := &config.Config{
		Interval:        100,
		ConcurrentLimit: 1,
		Checkpoint:      ckptPath,
		Repos: []config.RepoConfig{{
			"type": "shell_script", "name": "fast", "script": "true", "interval": 600,
		}},
	}
	m, err := NewManager(cfg)
	require.NoError(t, err)
	assert.Equal(t, invoked.UnixNano(), m.workersLastInvokeTime["fast"].UnixNano())
	assert.True(t, m.workers[0].GetStatus().Idle)

	// A repo whose interval has elapsed since the last invoke should be due.
	cfg2 := &config.Config{
		Interval:        100,
		ConcurrentLimit: 1,
		Checkpoint:      ckptPath,
		Repos: []config.RepoConfig{{
			"type": "shell_script", "name": "fast", "script": "true", "interval": 1,
		}},
	}
	m2, err := NewManager(cfg2)
	require.NoError(t, err)
	// Swap in an instrumented worker whose sync loop is running so a due scan
	// can be observed without depending on the host shell.
	fake := newFakeWorker("fast", 0, false, nil)
	fake.cfg["interval"] = 1
	m2.workers[0] = fake
	m2.workersLastInvokeTime["fast"] = invoked
	go fake.RunSync()
	m2.scanDue()
	assert.Equal(t, 1, len(m2.inFlight), "elapsed repo should be dispatched after scan")
	require.Eventually(t, func() bool { return fake.GetStatus().Idle }, time.Second, 5*time.Millisecond)
	_ = fake
}

func TestManagerStatusAPILatency(t *testing.T) {
	var workers []*fakeWorker
	for i := 0; i < 40; i++ {
		workers = append(workers, newFakeWorker(fmt.Sprintf("w%02d", i), 10*time.Millisecond, false, nil))
	}
	cfg := &config.Config{Interval: 100, ConcurrentLimit: 4}
	m := newTestManager(cfg, workers)
	go m.Run()

	api := NewRestfulAPI(m)
	srv := httptest.NewServer(api.GetAPIHandler())
	defer srv.Close()

	// Warm up so the handler stack is initialised.
	resp, err := http.Get(srv.URL + "/lug/v1/admin/manager/detail")
	require.NoError(t, err)
	resp.Body.Close()

	const n = 20
	latencies := make([]time.Duration, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := time.Now()
			r, err := http.Get(srv.URL + "/lug/v1/admin/manager/detail")
			if err == nil {
				r.Body.Close()
			}
			latencies[i] = time.Since(start)
		}(i)
	}
	wg.Wait()

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p95 := latencies[(n*95)/100-1]
	assert.LessOrEqual(t, p95, 200*time.Millisecond, "P95 latency was %v", p95)

	m.Exit()
}
