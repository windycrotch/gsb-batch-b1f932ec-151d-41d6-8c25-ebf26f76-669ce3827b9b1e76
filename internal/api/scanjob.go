package api

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/291-Group/LAN-Orangutan/internal/network"
	"github.com/291-Group/LAN-Orangutan/internal/notify"
	"github.com/291-Group/LAN-Orangutan/internal/scanlock"
	"github.com/291-Group/LAN-Orangutan/internal/storage"
	"github.com/291-Group/LAN-Orangutan/internal/types"
)

// percentUnknown is reported when a network has never been scanned before and
// there is therefore no timing history to estimate progress from.
const percentUnknown = -1

// scanLockWait bounds how long a job waits for another process (a CLI scan, or
// another server on the same data directory) to release the cross-process scan
// lock. A scan runs for minutes, so queuing behind one indefinitely would leave
// the progress panel stuck in "starting" with nothing to show; failing fast with
// a clear message is the honest behaviour, and the caller can retry. It is a
// variable rather than a const only so tests can grant more headroom on a
// saturated machine; production always uses the value set here.
var scanLockWait = 2 * time.Second

// Job statuses. "starting", "committing" and "cancelling" are internal
// transitions; snapshot maps them onto the public running/cancelled vocabulary
// so the UI keeps its four-state contract while every transition is
// synchronously observable inside the process.
const (
	statusStarting   = "starting"
	statusRunning    = "running"
	statusCommitting = "committing"
	statusCancelling = "cancelling"
	statusDone       = "done"
	statusCancelled  = "cancelled"
	statusFailed     = "failed"
)

// scanExecutor is the part of the scanner a scan job drives. The production
// implementation is *scanner.Scanner; tests substitute a deterministic fake so
// the cancellation, mutual-exclusion and commit contracts can be exercised
// without a network or nmap installed.
type scanExecutor interface {
	Scan(ctx context.Context, cidr string) (*types.ScanResult, error)
	CheckRateLimit(lastScan time.Time) (bool, time.Duration)
	DiscoverARP(ctx context.Context, cidrs []string) []types.Device
	DiscoverIPv6(ctx context.Context) []types.Device
	DiscoverMDNS(ctx context.Context) []types.Device
}

// scanJob tracks a scan running in the background. Scans of large networks take
// minutes, which is far too long to hold an HTTP request open, so the scan runs
// detached and the UI polls for progress.
//
// A job never writes the device list while it runs: every finding is buffered in
// commit and written once, atomically, by storage.CommitScan when the job
// completes. Cancellation and process exit therefore discard the buffer and
// leave the inventory exactly as it was, with no half-written records.
type scanJob struct {
	id       string
	networks []string
	cancel   context.CancelFunc
	// done is closed once the job reaches a terminal state.
	done chan struct{}

	mu     sync.RWMutex
	status string
	// discovering is set once every network has been swept and the job is on
	// the supplemental passes (ARP table, IPv6 neighbours, mDNS), which have
	// no timing history and no per-network identity to report.
	discovering      bool
	currentNetwork   string
	networkIndex     int // 1-based; 0 before the first network starts
	deviceCount      int
	startedAt        time.Time
	networkStartedAt time.Time
	// estimatedSeconds is how long the current network took to scan last time,
	// or 0 when it has never been scanned before.
	estimatedSeconds float64
	results          []networkScanSummary
	err              string
	// lockErr is the cross-process lock failure, when Acquire is what stopped
	// the job, so callers can answer 409 instead of a generic failure.
	lockErr error

	// commit buffers everything the job finds. It reaches storage only through
	// CommitScan, once, at successful completion.
	commit storage.ScanCommit

	// automatic marks a scan the background scanner started, as opposed to one
	// the user clicked. Set once at creation. The UI uses it to stay quiet for
	// automatic scans instead of popping the progress overlay on its own.
	automatic bool
}

// scanProgress is the snapshot of a job returned to the UI.
type scanProgress struct {
	JobID          string  `json:"job_id"`
	Status         string  `json:"status"`
	CurrentNetwork string  `json:"current_network,omitempty"`
	NetworkIndex   int     `json:"network_index"`
	NetworkCount   int     `json:"network_count"`
	DeviceCount    int     `json:"device_count"`
	Elapsed        float64 `json:"elapsed"`
	// Percent is the estimated completion of the whole job, or -1 when the
	// current network has no timing history and progress cannot be estimated.
	Percent float64 `json:"percent"`
	// Remaining is the estimated number of seconds left, omitted when unknown.
	Remaining *float64             `json:"remaining,omitempty"`
	Networks  []networkScanSummary `json:"networks"`
	Error     string               `json:"error,omitempty"`
	// Phase is "discover" while the sweeps are done and the job is asking the
	// network for IPv6 neighbours and mDNS names, so the UI can say so instead
	// of showing the last network stuck at the end of its bar. Empty otherwise.
	Phase string `json:"phase,omitempty"`
	// Automatic is true for a scan the background scanner started. The UI does
	// not show its progress overlay for these, so an automatic scan never pops
	// a dialog with a Cancel button on its own.
	Automatic bool `json:"automatic"`
}

// publicStatus maps an internal status onto the four statuses the UI knows.
// Crucially, "cancelling" is already observable as "cancelled": the moment a
// cancel request is accepted, the next progress poll stops seeing "running",
// without waiting for the scan goroutine to unwind.
func publicStatus(status string) string {
	switch status {
	case statusStarting, statusCommitting:
		return statusRunning
	case statusCancelling:
		return statusCancelled
	default:
		return status
	}
}

// isRunning reports whether the job still owns the single scan slot. A job that
// is cancelling or committing has not released it yet, so a second start must
// attach or be refused rather than race it for the cross-process lock.
func (j *scanJob) isRunning() bool {
	j.mu.RLock()
	defer j.mu.RUnlock()
	switch j.status {
	case statusStarting, statusRunning, statusCommitting, statusCancelling:
		return true
	}
	return false
}

// requestCancel atomically asks for the job to stop. It returns false (and
// changes nothing) when the job has already run to completion, failed or been
// cancelled, so a cancel that arrives a beat too late is answered with a
// conflict rather than a fake success. On success the status flips to
// cancelling synchronously and the scan context is cancelled, which kills the
// running nmap child and unwinds the job.
func (j *scanJob) requestCancel() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch j.status {
	case statusStarting, statusRunning:
		j.status = statusCancelling
		j.cancel()
		return true
	default:
		return false
	}
}

// enterCommitting is the single gate through which a job may publish its
// buffered results. It fails if a cancel landed while the last sweep was
// finishing, so a cancelled job can never commit, however close to the end the
// cancellation arrived.
func (j *scanJob) enterCommitting() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status != statusRunning {
		return false
	}
	j.status = statusCommitting
	return true
}

// snapshot returns the current progress of the job. The estimate is based on
// how long each network took to scan previously, which is real measured data,
// but it is only ever an estimate: nmap cannot report incremental progress for
// a ping sweep, so there is nothing more accurate to use.
func (j *scanJob) snapshot() scanProgress {
	j.mu.RLock()
	defer j.mu.RUnlock()

	status := publicStatus(j.status)
	p := scanProgress{
		JobID:          j.id,
		Status:         status,
		CurrentNetwork: j.currentNetwork,
		NetworkIndex:   j.networkIndex,
		NetworkCount:   len(j.networks),
		DeviceCount:    j.deviceCount,
		Elapsed:        time.Since(j.startedAt).Seconds(),
		Percent:        percentUnknown,
		Networks:       append([]networkScanSummary(nil), j.results...),
		Error:          j.err,
		Automatic:      j.automatic,
	}

	// Only a job that ran to completion is 100%. A cancelled or failed job
	// stopped wherever it stopped, so leave its progress unknown rather than
	// reporting it as finished.
	if j.status == statusDone {
		p.Percent = 100
		return p
	}
	if status != statusRunning {
		return p
	}

	// The supplemental passes are quick and unmeasured: no estimate, and no
	// network to name.
	if j.discovering {
		p.Phase = "discover"
		return p
	}

	// Without timing history for the current network there is no honest way to
	// estimate progress, so report it as unknown and let the UI show an
	// indeterminate state rather than invent a number.
	if j.estimatedSeconds <= 0 || j.networkIndex == 0 {
		return p
	}

	// Weight every network equally: finished ones count in full, and the
	// current one counts as its own elapsed fraction. Cap the fraction just
	// below 1 so a network that overruns its estimate does not appear complete
	// while it is still working.
	fraction := time.Since(j.networkStartedAt).Seconds() / j.estimatedSeconds
	if fraction > 0.99 {
		fraction = 0.99
	}
	p.Percent = (float64(j.networkIndex-1) + fraction) / float64(len(j.networks)) * 100

	remaining := (1 - fraction) * j.estimatedSeconds
	p.Remaining = &remaining
	return p
}

// startScanJob begins scanning the given networks in the background. The caller
// must hold h.jobMu. automatic marks a scan the background scanner started, so
// the UI can stay quiet for it.
func (h *Handler) startScanJob(networks []string, automatic bool) *scanJob {
	// Descend from h.scanCtx (the server's shutdown context) rather than
	// context.Background(), so cancelling it at shutdown cancels a running scan.
	ctx, cancel := context.WithCancel(h.scanCtx)

	job := &scanJob{
		id:        fmt.Sprintf("scan-%d", time.Now().UnixNano()),
		networks:  networks,
		cancel:    cancel,
		done:      make(chan struct{}),
		status:    statusStarting,
		startedAt: time.Now(),
		results:   make([]networkScanSummary, 0, len(networks)),
		automatic: automatic,
		commit:    storage.ScanCommit{Networks: make([]storage.NetworkScan, 0, len(networks))},
	}

	h.scanWG.Add(1)
	go func() {
		defer h.scanWG.Done()
		job.run(ctx, h)
	}()
	return job
}

// run executes the whole scan lifecycle: take the cross-process lock, sweep the
// networks, run the supplemental passes, and either commit the buffered
// findings atomically or discard them. A network that is rate limited or fails
// does not abort the job, so one bad interface cannot hide results from the
// others.
func (j *scanJob) run(ctx context.Context, h *Handler) {
	// Signal waiters (the synchronous endpoint and shutdown) exactly once.
	defer close(j.done)
	// Tell the webhooks what this scan changed, once it is over. A discarded
	// (cancelled) job changes nothing, so Finish finds no events.
	defer notify.Begin(h.store).Finish()

	// The storage limits and the service-detection flag live in components
	// that only learn of a change when told. The Settings page tells them; a
	// change made with the CLI in another process cannot, so apply what the
	// state file says before every scan.
	h.applyLiveSettings()

	// Mutual exclusion across processes: the CLI and another server sharing
	// this data directory must not merge into the device file at the same time.
	// The lock is held for the whole scan-and-commit sequence and released on
	// every exit path, including cancellation.
	lock := scanlock.New(h.dataDir)
	if err := lock.Acquire(scanLockWait); err != nil {
		j.mu.Lock()
		j.lockErr = err
		j.mu.Unlock()
		j.finish(statusFailed, "could not start scan: "+err.Error())
		return
	}
	defer func() { _ = lock.Release() }()

	// A cancel (or shutdown) that arrived while queued for the lock means the
	// job never starts scanning.
	if ctx.Err() != nil {
		j.finish(statusCancelled, "")
		return
	}
	j.setStatus(statusRunning)

	// The networks that actually completed, for the ARP-table pass below.
	var scannedCIDRs []string

	for i, cidr := range j.networks {
		if ctx.Err() != nil {
			j.finish(statusCancelled, "")
			return
		}

		j.beginNetwork(cidr, i+1, h.store.GetLastDuration(cidr))

		summary := networkScanSummary{Network: cidr}

		lastScan := h.store.GetLastScan(cidr)
		if canScan, waitTime := h.exec.CheckRateLimit(lastScan); !canScan {
			summary.Status = "skipped"
			summary.Error = "rate limited, wait " + waitTime.Round(time.Second).String()
			j.addResult(summary, 0)
			continue
		}

		// scanNetworkBuffered applies its own per-network timeout and only
		// returns findings; nothing is written yet.
		result, err := h.scanNetworkBuffered(ctx, cidr)

		if err != nil {
			// A cancelled job surfaces as a scan error, but it is not a failure.
			if ctx.Err() != nil {
				j.finish(statusCancelled, "")
				return
			}
			summary.Status = "failed"
			summary.Error = err.Error()
			j.addResult(summary, 0)
			continue
		}

		summary.Status = "scanned"
		summary.DeviceCount = result.DeviceCount
		summary.Duration = result.Duration
		j.addResult(summary, result.DeviceCount)
		j.commit.Networks = append(j.commit.Networks, storage.NetworkScan{
			CIDR:     cidr,
			Devices:  result.Devices,
			Duration: result.Duration,
			Scanner:  result.Scanner,
		})
		scannedCIDRs = append(scannedCIDRs, cidr)
	}

	// Supplemental discovery, once for the whole job: IPv6 neighbors (an IPv6
	// subnet cannot be swept) and mDNS announcements. Both merge as secondary
	// sources so they enrich rather than overwrite. A cancelled job skips them.
	// The ARP table holds devices this machine has spoken to that did not answer
	// nmap's ARP probe during the sweep, which is ordinary for hardware that
	// sleeps. Restricted to the networks just scanned so container bridges and
	// VPN peers cannot appear as LAN devices.
	j.beginDiscovery()
	if ctx.Err() != nil {
		j.finish(statusCancelled, "")
		return
	}
	if arp := h.exec.DiscoverARP(ctx, scannedCIDRs); len(arp) > 0 {
		if ctx.Err() != nil {
			j.finish(statusCancelled, "")
			return
		}
		j.commit.Supplemental = append(j.commit.Supplemental, storage.SupplementalScan{Devices: arp})
		j.addResult(networkScanSummary{Network: "ARP table", Status: "scanned", DeviceCount: len(arp)}, 0)
	}
	// An IPv6 network in the list was already scanned through the neighbour
	// table, so running the neighbour pass again would count its devices twice.
	if ctx.Err() == nil && !network.HasIPv6Network(scannedCIDRs) {
		if ipv6 := h.exec.DiscoverIPv6(ctx); len(ipv6) > 0 {
			if ctx.Err() != nil {
				j.finish(statusCancelled, "")
				return
			}
			j.commit.IPv6 = &storage.IPv6Scan{Devices: ipv6}
			j.addResult(networkScanSummary{Network: "IPv6 neighbors", Status: "scanned", DeviceCount: len(ipv6)}, len(ipv6))
		}
	}
	if ctx.Err() != nil {
		j.finish(statusCancelled, "")
		return
	}
	if mdns := h.exec.DiscoverMDNS(ctx); len(mdns) > 0 {
		if ctx.Err() != nil {
			j.finish(statusCancelled, "")
			return
		}
		j.commit.Supplemental = append(j.commit.Supplemental, storage.SupplementalScan{Devices: mdns})
		j.addResult(networkScanSummary{Network: "mDNS", Status: "scanned", DeviceCount: len(mdns)}, len(mdns))
	}

	if ctx.Err() != nil {
		j.finish(statusCancelled, "")
		return
	}

	// Publish atomically, but only if no cancel landed during the final passes.
	// enterCommitting is the last race check: after this point a cancel request
	// is answered with a conflict, because the job is already publishing.
	if !j.enterCommitting() {
		j.finish(statusCancelled, "")
		return
	}
	if err := h.store.CommitScan(j.commit); err != nil {
		j.finish(statusFailed, "failed to save devices: "+err.Error())
		return
	}
	j.finish(statusDone, "")
}

// scanNetworkBuffered scans one network and returns its findings without
// touching storage. The per-network timeout mirrors the old synchronous path.
func (h *Handler) scanNetworkBuffered(ctx context.Context, cidr string) (*types.ScanResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	result, err := h.exec.Scan(ctx, cidr)
	if err != nil {
		return nil, err
	}
	if !result.Success {
		return nil, errors.New(result.Error)
	}
	return result, nil
}

// setStatus records an internal status transition.
func (j *scanJob) setStatus(status string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.status = status
}

// beginNetwork records that the job has started scanning a network.
func (j *scanJob) beginNetwork(cidr string, index int, estimate float64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.currentNetwork = cidr
	j.networkIndex = index
	j.networkStartedAt = time.Now()
	j.estimatedSeconds = estimate
}

// beginDiscovery records that the per-network sweeps are over and the
// supplemental passes have started.
func (j *scanJob) beginDiscovery() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.discovering = true
	j.currentNetwork = ""
}

// addResult records the outcome of one network.
func (j *scanJob) addResult(summary networkScanSummary, devices int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.results = append(j.results, summary)
	j.deviceCount += devices
}

// finish marks the job as no longer running. A terminal status is never
// overwritten, so the done/cancelled/failed decision taken inside run cannot be
// changed by a late transition.
func (j *scanJob) finish(status, errMsg string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch j.status {
	case statusDone, statusCancelled, statusFailed:
		return
	}
	j.status = status
	j.err = errMsg
	j.currentNetwork = ""
}

// lockFailure reports the cross-process lock error that stopped the job, if
// that is what happened.
func (j *scanJob) lockFailure() error {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.lockErr
}

// adopt marks a running job as user-initiated. When someone clicks Scan while
// the background scanner is mid-scan, the manual request attaches to that scan
// (rather than being rejected) and adopts it so the progress overlay follows it
// to completion instead of treating it as a silent automatic scan.
func (j *scanJob) adopt() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.automatic = false
}

// StartBackgroundScanner re-scans the detected networks every interval so the
// device list stays current on its own, without anyone clicking Scan or keeping
// a browser open. It reuses the same job path, the one-scan-at-a-time guard and
// the per-network rate limiting as a manual scan, and stops when ctx is
// cancelled. A non-positive interval disables it. The ticker always runs so the
// user can switch continuous scanning on and off at runtime; runBackgroundScan
// skips the actual scan while the setting is off.
func (h *Handler) StartBackgroundScanner(ctx context.Context) {
	go func() {
		// Scan shortly after startup so a freshly started server does not sit
		// empty until the first interval elapses.
		startup := time.NewTimer(5 * time.Second)
		defer startup.Stop()
		select {
		case <-ctx.Done():
			return
		case <-startup.C:
		}
		h.runBackgroundScan()

		// The interval is read fresh before each wait, so a change from the
		// Settings page takes effect on the next cycle without a restart. A
		// per-cycle timer rather than a fixed ticker is what makes that possible.
		for {
			timer := time.NewTimer(h.backgroundScanInterval())
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				h.runBackgroundScan()
			}
		}
	}()
}

// minBackgroundScanSeconds floors the automatic scan interval so a stray small
// override cannot spin the loop; the per-network rate limit already prevents any
// one network from being scanned more often than min_scan_interval.
const minBackgroundScanSeconds = 10

// backgroundScanInterval is how long to wait between automatic scans: the UI
// override if set, otherwise the configured interval, floored for safety.
func (h *Handler) backgroundScanInterval() time.Duration {
	secs := h.store.ScanIntervalOrDefault(h.cfg.Scanning.ScanInterval)
	if secs < minBackgroundScanSeconds {
		secs = minBackgroundScanSeconds
	}
	return time.Duration(secs) * time.Second
}

// runBackgroundScan starts one scan of all detected networks, unless a scan is
// already running. The job itself skips any network that was scanned too
// recently, so this never scans a network more often than the rate limit
// allows, however short the interval.
func (h *Handler) runBackgroundScan() {
	// The ticker always runs so the setting can be toggled at runtime; skip the
	// actual scan when continuous scanning is currently switched off.
	if !h.store.ContinuousScanEnabled(h.cfg.Scanning.ContinuousScan) {
		return
	}

	networks, err := h.resolveScanTargets("all")
	if err != nil || len(networks) == 0 {
		return
	}

	h.jobMu.Lock()
	defer h.jobMu.Unlock()

	if h.job != nil && h.job.isRunning() {
		return
	}
	h.job = h.startScanJob(networks, true)
}
