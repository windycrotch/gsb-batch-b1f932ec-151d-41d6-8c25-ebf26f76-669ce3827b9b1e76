package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/291-Group/LAN-Orangutan/internal/auth"
	"github.com/291-Group/LAN-Orangutan/internal/config"
	"github.com/291-Group/LAN-Orangutan/internal/scanlock"
	"github.com/291-Group/LAN-Orangutan/internal/storage"
	"github.com/291-Group/LAN-Orangutan/internal/types"
)

// fakeExecutor is a deterministic scanner for job tests: no nmap, no network.
// A scan blocks until the fake says it may finish or the context is cancelled,
// so the tests can drive the exact cancellation and concurrency timings the
// acceptance criteria describe.
type fakeExecutor struct {
	mu sync.Mutex

	// gate, when non-nil, is waited on inside every Scan until closed or the
	// context ends. Tests close it to let a sweep complete.
	gate        chan struct{}
	scanStarted chan struct{}
	scans       int
	// devicesPerScan is how many devices each completed sweep reports.
	devicesPerScan int
	// failScan makes Scan return an unsuccessful result.
	failScan bool
	// rateLimited makes CheckRateLimit refuse.
	rateLimited bool
}

func newFakeExecutor(devicesPerScan int) *fakeExecutor {
	return &fakeExecutor{
		gate:           make(chan struct{}),
		scanStarted:    make(chan struct{}, 1),
		devicesPerScan: devicesPerScan,
	}
}

func (f *fakeExecutor) Scan(ctx context.Context, cidr string) (*types.ScanResult, error) {
	f.mu.Lock()
	f.scans++
	started := f.scanStarted
	gate := f.gate
	fail := f.failScan
	count := f.devicesPerScan
	f.mu.Unlock()

	select {
	case started <- struct{}{}:
	default:
	}

	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if fail {
		return &types.ScanResult{Success: false, Error: "simulated scan failure", Network: cidr}, nil
	}
	devices := make([]types.Device, 0, count)
	for i := 0; i < count; i++ {
		devices = append(devices, types.Device{
			IP:       fmt.Sprintf("192.0.2.%d", i+1),
			MAC:      fmt.Sprintf("02:00:00:00:00:%02x", i+1),
			Hostname: fmt.Sprintf("host-%d", i+1),
		})
	}
	return &types.ScanResult{
		Success:     true,
		Devices:     devices,
		DeviceCount: len(devices),
		Network:     cidr,
		Scanner:     "fake",
		Duration:    0.01,
	}, nil
}

func (f *fakeExecutor) CheckRateLimit(_ time.Time) (bool, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rateLimited {
		return false, time.Second
	}
	return true, 0
}

func (f *fakeExecutor) DiscoverARP(context.Context, []string) []types.Device { return nil }
func (f *fakeExecutor) DiscoverIPv6(context.Context) []types.Device          { return nil }
func (f *fakeExecutor) DiscoverMDNS(context.Context) []types.Device          { return nil }

func (f *fakeExecutor) scanCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scans
}

// testDataDir creates a temp directory whose cleanup retries past the Windows
// quirk where a renamed data file keeps a transient kernel handle, which makes
// t.TempDir's one-shot removal report a spurious "directory not empty".
func testDataDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "orangutan-job-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		deadline := time.Now().Add(3 * time.Second)
		for {
			if err := os.RemoveAll(dir); err == nil {
				return
			}
			if time.Now().After(deadline) {
				return // best effort; the test's own assertions already passed
			}
			time.Sleep(25 * time.Millisecond)
		}
	})
	return dir
}

// newJobTestAPI builds a handler wired to a fake executor and a real on-disk
// store in a temp data directory (which also hosts the scan lock).
func newJobTestAPI(t *testing.T, fake *fakeExecutor) (*Handler, *storage.Storage) {
	t.Helper()
	dir := testDataDir(t)
	store, err := storage.New(filepath.Join(dir, "devices.json"), filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	authn, err := auth.New("", time.Hour)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	h := NewHandler(store, cfg, authn)
	h.exec = fake
	return h, store
}

func (h *Handler) serveJSON(method, target string) (int, types.APIResponse) {
	req := httptest.NewRequest(method, target, nil)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp types.APIResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp
}

func progressOf(h *Handler) scanProgress {
	_, resp := h.serveJSON(http.MethodGet, "/api/scan/progress")
	var p scanProgress
	data, _ := json.Marshal(resp.Data)
	_ = json.Unmarshal(data, &p)
	return p
}

// asyncWaitDeadline bounds waits for a goroutine to unwind on a loaded CI
// machine. It is deliberately generous: it is not the product's timing budget
// (the real budgets — sub-millisecond status flips and the 5s shutdown unwind —
// are asserted separately and synchronously), just the test's tolerance for
// scheduler starvation while every package runs at once.
const asyncWaitDeadline = 30 * time.Second

// waitFor polls until cond is true or the test deadline is reached.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(asyncWaitDeadline)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// waitForScanStarted blocks until the fake's next Scan call enters. wantCount
// is the total number of Scan calls to wait for, so tests that run several jobs
// in sequence wait on the counter rather than a one-shot channel signal.
func waitForScanStarted(t *testing.T, fake *fakeExecutor) {
	t.Helper()
	waitForScanCount(t, fake, 1)
}

func waitForScanCount(t *testing.T, fake *fakeExecutor, want int) {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d scan(s) to start", want), func() bool {
		return fake.scanCount() >= want
	})
}

// startScanThroughAPI drives POST /api/scan/start and returns its status.
func startScanThroughAPI(h *Handler, network string) (int, types.APIResponse) {
	return h.serveJSON(http.MethodPost, "/api/scan/start?network="+network)
}

// externalLock is the scan lock as another process would hold it.
type externalLock struct{ dir string }

func newExternalLock(t *testing.T, dataDir string) *externalLock {
	t.Helper()
	lock := scanlock.New(dataDir)
	if err := lock.Acquire(0); err != nil {
		t.Fatalf("external Acquire: %v", err)
	}
	// Sanity: the lock directory exists with a holder record.
	if _, err := os.Stat(filepath.Join(dataDir, ".scan-lock", "holder.json")); err != nil {
		t.Fatalf("external holder record missing: %v", err)
	}
	return &externalLock{dir: dataDir}
}

func (e *externalLock) release() {
	_ = os.RemoveAll(filepath.Join(e.dir, ".scan-lock"))
}

// --- Cancellation ---------------------------------------------------------

// Once a cancel is accepted, progress must stop reporting "running" promptly,
// and the buffered findings must never reach the device list.
func TestScanCancelStopsQuicklyAndWritesNothing(t *testing.T) {
	fake := newFakeExecutor(25)
	h, store := newJobTestAPI(t, fake)

	code, _ := startScanThroughAPI(h, "192.0.2.0/24")
	if code != http.StatusOK {
		t.Fatalf("start status = %d", code)
	}

	// Let the sweep enter, then cancel while it is blocked inside Scan.
	waitForScanStarted(t, fake)
	if p := progressOf(h); p.Status != "running" {
		t.Fatalf("pre-cancel status = %q, want running", p.Status)
	}

	cancelAt := time.Now()
	code, _ = h.serveJSON(http.MethodPost, "/api/scan/cancel")
	if code != http.StatusOK {
		t.Fatalf("cancel status = %d", code)
	}

	// The very next progress read must already be non-running.
	p := progressOf(h)
	if p.Status == "running" {
		t.Fatal("progress still running immediately after cancel")
	}
	if p.Status != "cancelled" {
		t.Fatalf("post-cancel status = %q, want cancelled", p.Status)
	}
	if elapsed := time.Since(cancelAt); elapsed > 2*time.Second {
		t.Fatalf("progress took %v to leave running, budget 2s", elapsed)
	}

	// The blocked Scan unwinds when its context is cancelled and the job settles.
	waitFor(t, "cancelled job", func() bool { return progressOf(h).Status == "cancelled" })

	if len(store.GetDevices()) != 0 {
		t.Fatalf("cancelled scan wrote %d devices; buffered results must be discarded", len(store.GetDevices()))
	}
	if !store.GetLastScan("192.0.2.0/24").IsZero() {
		t.Fatal("cancelled scan moved the last-scan timestamp")
	}
}

// A cancel that lands after the scan finished is a conflict, never a fake
// success, and the completed results are kept.
func TestScanCancelAfterCompletionIsConflict(t *testing.T) {
	fake := newFakeExecutor(10)
	h, store := newJobTestAPI(t, fake)

	code, _ := startScanThroughAPI(h, "192.0.2.0/24")
	if code != http.StatusOK {
		t.Fatalf("start status = %d", code)
	}
	waitForScanStarted(t, fake)
	close(fake.gate) // let the sweep finish and commit

	waitFor(t, "done", func() bool { return progressOf(h).Status == "done" })

	code, resp := h.serveJSON(http.MethodPost, "/api/scan/cancel")
	if code != http.StatusConflict {
		t.Fatalf("late cancel status = %d, want 409; resp=%+v", code, resp)
	}
	if len(store.GetDevices()) != 10 {
		t.Fatalf("completed scan should keep its 10 devices, got %d", len(store.GetDevices()))
	}

	// A second cancel on the same finished job is still a conflict.
	if code, _ := h.serveJSON(http.MethodPost, "/api/scan/cancel"); code != http.StatusConflict {
		t.Fatalf("second cancel = %d, want 409", code)
	}
}

// Cancel with no job at all is a conflict.
func TestScanCancelWithNoJobIsConflict(t *testing.T) {
	fake := newFakeExecutor(1)
	h, _ := newJobTestAPI(t, fake)
	if code, _ := h.serveJSON(http.MethodPost, "/api/scan/cancel"); code != http.StatusConflict {
		t.Fatalf("cancel with no job = %d, want 409", code)
	}
}

// --- Concurrency ----------------------------------------------------------

// Two starts at the same time produce exactly one scan: the loser attaches to
// the winner's job and observes the same job id and progress, and only one
// sweep runs and one commit happens.
func TestConcurrentStartsRunOneJob(t *testing.T) {
	fake := newFakeExecutor(20)
	h, store := newJobTestAPI(t, fake)

	const requesters = 8
	var wg sync.WaitGroup
	ids := make([]string, requesters)
	codes := make([]int, requesters)
	start := make(chan struct{})
	for i := 0; i < requesters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var resp types.APIResponse
			codes[i], resp = startScanThroughAPI(h, "192.0.2.0/24")
			var p scanProgress
			if d, err := json.Marshal(resp.Data); err == nil {
				_ = json.Unmarshal(d, &p)
			}
			ids[i] = p.JobID
		}(i)
	}
	close(start)
	wg.Wait()

	first := ids[0]
	if first == "" {
		t.Fatal("first request returned no job id")
	}
	for i := 0; i < requesters; i++ {
		if codes[i] != http.StatusOK {
			t.Errorf("requester %d got status %d", i, codes[i])
		}
		if ids[i] != first {
			t.Errorf("requester %d got job %q, want shared job %q", i, ids[i], first)
		}
	}

	// The job acquires the cross-process lock asynchronously before its first
	// sweep; wait for that sweep to enter rather than assume it has.
	waitForScanStarted(t, fake)
	if got := fake.scanCount(); got != 1 {
		t.Errorf("executor ran %d sweeps, want exactly 1", got)
	}

	close(fake.gate)
	waitFor(t, "done", func() bool { return progressOf(h).Status == "done" })
	if len(store.GetDevices()) != 20 {
		t.Fatalf("device count = %d, want 20 with no duplicate writes", len(store.GetDevices()))
	}
}

// Twenty scan requests, each with a concurrent duplicate while it runs, never
// grow the list through duplicate writes: every completed scan commits the same
// 500 devices keyed by IP.
func TestTwentyScanRequestsNoDuplicateGrowth(t *testing.T) {
	const devices = 500
	fake := newFakeExecutor(devices)
	h, store := newJobTestAPI(t, fake)

	for i := 0; i < 20; i++ {
		// Re-arm the gate before this iteration's scan starts so the new sweep
		// blocks on a fresh channel rather than observing the one closed last
		// iteration.
		fake.mu.Lock()
		fake.gate = make(chan struct{})
		fake.mu.Unlock()

		code, _ := startScanThroughAPI(h, "192.0.2.0/24")
		if code != http.StatusOK {
			t.Fatalf("request %d start status = %d", i, code)
		}
		// A concurrent second request while this one runs must attach, not
		// become a second writer.
		if code2, resp2 := startScanThroughAPI(h, "192.0.2.0/24"); code2 != http.StatusOK || !resp2.Success {
			t.Fatalf("concurrent request %d status = %d resp=%+v", i, code2, resp2)
		}

		// Wait for this iteration's sweep to have entered before releasing it.
		waitForScanCount(t, fake, i+1)
		fake.mu.Lock()
		gate := fake.gate
		fake.mu.Unlock()
		close(gate)
		waitFor(t, "done", func() bool {
			p := progressOf(h)
			return p.Status == "done" || p.Status == "failed"
		})
		if p := progressOf(h); p.Status == "failed" {
			t.Fatalf("iteration %d failed: %s", i, p.Error)
		}

		if n := len(store.GetDevices()); n != devices {
			t.Fatalf("after request %d device count = %d, want %d", i, n, devices)
		}
	}
}

// A new scan cannot start while the previous one is still running.
func TestStartWhileRunningAttachesInsteadOfSecondWriter(t *testing.T) {
	fake := newFakeExecutor(5)
	h, _ := newJobTestAPI(t, fake)

	if first, _ := startScanThroughAPI(h, "192.0.2.0/24"); first != http.StatusOK {
		t.Fatalf("first start = %d", first)
	}
	waitForScanStarted(t, fake)

	second, resp := startScanThroughAPI(h, "198.51.100.0/24")
	if second != http.StatusOK {
		t.Fatalf("attaching start = %d", second)
	}
	var p scanProgress
	d, _ := json.Marshal(resp.Data)
	_ = json.Unmarshal(d, &p)
	if p.Status != "running" {
		t.Fatalf("attached progress status = %q, want running", p.Status)
	}
	if fake.scanCount() != 1 {
		t.Fatalf("two writers started: %d sweeps", fake.scanCount())
	}

	close(fake.gate)
	waitFor(t, "done", func() bool { return progressOf(h).Status == "done" })
}

// --- Restart / in-memory state --------------------------------------------

// A handler is born idle: with no job, progress reports idle and a cancel is a
// conflict. Scan state lives only in memory, so a restart cannot resurrect a
// "running" panel.
func TestFreshHandlerReportsIdle(t *testing.T) {
	fake := newFakeExecutor(1)
	h, _ := newJobTestAPI(t, fake)

	if p := progressOf(h); p.Status != "idle" {
		t.Fatalf("fresh progress = %q, want idle", p.Status)
	}
	if code, _ := h.serveJSON(http.MethodPost, "/api/scan/cancel"); code != http.StatusConflict {
		t.Fatalf("fresh cancel = %d, want 409", code)
	}
}

// After a scan finishes and the handler is replaced (simulating a restart over
// the same data directory), the new handler reports idle while the committed
// devices remain on disk.
func TestRestartReturnsIdleWithCommittedDevicesIntact(t *testing.T) {
	fake := newFakeExecutor(30)
	dir := testDataDir(t)
	storePath := filepath.Join(dir, "devices.json")
	statePath := filepath.Join(dir, "state.json")

	store, err := storage.New(storePath, statePath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Storage.DataDir = dir
	authn, _ := auth.New("", time.Hour)
	h := NewHandler(store, cfg, authn)
	h.exec = fake

	if code, _ := startScanThroughAPI(h, "192.0.2.0/24"); code != http.StatusOK {
		t.Fatal("start failed")
	}
	waitForScanStarted(t, fake)
	close(fake.gate)
	waitFor(t, "done", func() bool { return progressOf(h).Status == "done" })
	if len(store.GetDevices()) != 30 {
		t.Fatalf("committed devices = %d, want 30", len(store.GetDevices()))
	}

	// Simulate the process restarting: a brand new handler over the same files.
	store2, err := storage.New(storePath, statePath)
	if err != nil {
		t.Fatal(err)
	}
	h2 := NewHandler(store2, cfg, authn)
	h2.exec = newFakeExecutor(1)
	if p := progressOf(h2); p.Status != "idle" {
		t.Fatalf("post-restart status = %q, want idle (no residual running state)", p.Status)
	}
	if len(store2.GetDevices()) != 30 {
		t.Fatalf("post-restart devices = %d, want 30 preserved", len(store2.GetDevices()))
	}
}

// --- Shutdown context ------------------------------------------------------

// Cancelling the server's scan context stops a running job and discards its
// buffer, the same path the SIGTERM handler takes.
func TestShutdownContextCancelsRunningScan(t *testing.T) {
	fake := newFakeExecutor(15)
	h, store := newJobTestAPI(t, fake)

	ctx, cancel := context.WithCancel(context.Background())
	h.SetScanContext(ctx)

	if code, _ := startScanThroughAPI(h, "192.0.2.0/24"); code != http.StatusOK {
		t.Fatal("start failed")
	}
	waitForScanStarted(t, fake)

	cancel() // the shutdown signal path

	waitFor(t, "cancelled after shutdown", func() bool {
		return progressOf(h).Status == "cancelled"
	})
	h.WaitForScans() // must return: the goroutine unwound

	if len(store.GetDevices()) != 0 {
		t.Fatalf("shutdown-cancelled scan wrote %d devices", len(store.GetDevices()))
	}
}

// --- Synchronous endpoint --------------------------------------------------

// The legacy GET /api/scan runs through the same job machinery and commits
// exactly once.
func TestSynchronousScanUsesJobAndCommits(t *testing.T) {
	fake := newFakeExecutor(12)
	h, store := newJobTestAPI(t, fake)
	close(fake.gate)

	code, resp := h.serveJSON(http.MethodGet, "/api/scan?network=192.0.2.0/24")
	if code != http.StatusOK {
		t.Fatalf("sync scan = %d resp=%+v", code, resp)
	}
	if !resp.Success {
		t.Fatalf("sync scan unsuccessful: %+v", resp)
	}
	if len(store.GetDevices()) != 12 {
		t.Fatalf("sync scan committed %d devices, want 12", len(store.GetDevices()))
	}
	if p := progressOf(h); p.Status != "done" {
		t.Fatalf("post-sync progress = %q, want done", p.Status)
	}
}

// A synchronous scan that attaches to a running job waits for that same job
// rather than starting a second writer.
func TestSynchronousScanAttachesToRunningJob(t *testing.T) {
	fake := newFakeExecutor(7)
	h, _ := newJobTestAPI(t, fake)

	if code, _ := startScanThroughAPI(h, "192.0.2.0/24"); code != http.StatusOK {
		t.Fatal("background start failed")
	}
	waitForScanStarted(t, fake)

	done := make(chan struct{})
	go func() {
		code, _ := h.serveJSON(http.MethodGet, "/api/scan?network=192.0.2.0/24")
		if code != http.StatusOK {
			t.Errorf("attaching sync scan = %d", code)
		}
		close(done)
	}()

	// Give the synchronous request time to block on the job.
	time.Sleep(50 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("synchronous scan returned before the shared job finished")
	default:
	}
	if fake.scanCount() != 1 {
		t.Fatalf("sync attach started a second sweep: %d", fake.scanCount())
	}

	close(fake.gate)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("synchronous scan never returned after the job finished")
	}
}

// A cancel accepted while the job is still queued for the cross-process lock
// (the "starting" phase) must still take effect immediately and the job must
// settle cancelled without scanning once the wait ends.
func TestScanCancelWhileWaitingForLock(t *testing.T) {
	fake := newFakeExecutor(5)
	h, store := newJobTestAPI(t, fake)
	// Keep the job queued long enough for the cancel to land while it is still
	// inside the Acquire wait (the production wait of 2s would also work; the
	// test uses a shorter value to stay fast). Restored afterwards.
	originalWait := scanLockWait
	scanLockWait = time.Second
	t.Cleanup(func() { scanLockWait = originalWait })

	external := newExternalLock(t, h.dataDir)
	defer external.release()

	if code, _ := startScanThroughAPI(h, "192.0.2.0/24"); code != http.StatusOK {
		t.Fatal("start should be accepted")
	}
	waitFor(t, "starting status", func() bool {
		p := progressOf(h)
		return p.Status == "running" // "starting" maps to the public "running"
	})

	// Cancel while the job is blocked acquiring the lock.
	if code, _ := h.serveJSON(http.MethodPost, "/api/scan/cancel"); code != http.StatusOK {
		t.Fatalf("cancel while starting = %d", code)
	}
	if p := progressOf(h); p.Status != "cancelled" {
		t.Fatalf("status after cancel = %q, want cancelled", p.Status)
	}

	// Releasing the external lock lets the queued job's Acquire return; it must
	// then notice the cancellation and never run a sweep or write anything.
	external.release()
	waitFor(t, "cancelled settlement", func() bool { return progressOf(h).Status == "cancelled" })
	if fake.scanCount() != 0 {
		t.Fatalf("cancelled-while-queued job ran %d sweeps", fake.scanCount())
	}
	if len(store.GetDevices()) != 0 {
		t.Fatal("cancelled-while-queued job wrote devices")
	}
}

// --- Cross-process lock ----------------------------------------------------

// When another process already holds the scan lock, a new job fails cleanly
// with a failed status and never runs a sweep or writes devices.
func TestJobFailsWhenCrossProcessLockHeld(t *testing.T) {
	fake := newFakeExecutor(5)
	h, store := newJobTestAPI(t, fake)

	// Simulate the lock a CLI process would hold.
	external := newExternalLock(t, h.dataDir)
	defer external.release()

	if code, _ := startScanThroughAPI(h, "192.0.2.0/24"); code != http.StatusOK {
		t.Fatal("start endpoint should accept; the job failure surfaces in progress")
	}
	waitFor(t, "failed job", func() bool { return progressOf(h).Status == "failed" })
	if p := progressOf(h); p.Status != "failed" {
		t.Fatalf("status = %q, want failed", p.Status)
	}
	if fake.scanCount() != 0 {
		t.Fatal("a locked-out job must not run any sweep")
	}
	if len(store.GetDevices()) != 0 {
		t.Fatal("a locked-out job must not write devices")
	}
}
