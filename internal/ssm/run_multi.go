package ssm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// Outcome is the terminal classification of one instance's participation in a
// multi-instance run. Every participating instance ends with exactly one.
type Outcome string

const (
	// OutcomeSuccess means the remote command ran and exited with code 0.
	OutcomeSuccess Outcome = "success"
	// OutcomeFailure means the command was attempted and did not succeed: a
	// non-zero exit code, an SSM error (undeliverable, terminated, access
	// denied, ...), or a failure to send or poll the command.
	OutcomeFailure Outcome = "failure"
	// OutcomeTimeout means the client-side --timeout elapsed before the
	// command reached a terminal status, or SSM reported TimedOut.
	OutcomeTimeout Outcome = "timeout"
	// OutcomeCancelled means the batch was interrupted before this instance's
	// command reached a terminal status, including instances whose command was
	// never dispatched.
	OutcomeCancelled Outcome = "cancelled"
)

// IsSuccess reports whether the run succeeded on this instance.
func (o Outcome) IsSuccess() bool { return o == OutcomeSuccess }

// TargetResult is the outcome of running a command on one instance as part
// of a multi-instance run. Every participating instance produces exactly one
// TargetResult, and every TargetResult carries a non-empty Outcome.
type TargetResult struct {
	Instance InstanceInfo
	Result   *Result
	Err      error
	Outcome  Outcome
}

// TargetInfo converts listed instance metadata into a TargetInfo so the
// correct Run Command document can be chosen without an extra EC2 lookup.
func (i InstanceInfo) TargetInfo() TargetInfo {
	info := TargetInfo{InstanceID: i.InstanceID}
	if strings.EqualFold(i.Platform, "windows") {
		info.Platform = ec2types.PlatformValuesWindows
	}
	return info
}

// Label returns the instance Name tag, falling back to the instance ID.
func (i InstanceInfo) Label() string {
	if i.Name != "" {
		return i.Name
	}
	return i.InstanceID
}

// errNotStarted is the error attached to an instance that never had its
// command dispatched, typically because the batch was interrupted while the
// instance was still queued. It wraps context.Canceled so callers can test for
// it with errors.Is.
var errNotStarted = fmt.Errorf("command was not started: %w", context.Canceled)

// Interrupt budget: from the moment cancellation is observed, the batch must
// return within interruptHardBudget. Workers get interruptWorkerGrace to notice
// cancellation and finish (or be abandoned); the remainder is spent on the
// best-effort CancelCommand calls for commands that were already dispatched.
const (
	interruptHardBudget  = 2 * time.Second
	interruptWorkerGrace = 1200 * time.Millisecond
	interruptCancelPhase = 1800 * time.Millisecond
)

// timeoutCancelJoinGrace bounds how long a finished batch waits for the
// best-effort cancellations of timed-out commands. Results are already final
// at that point, so this only makes a fast cancellation observable; a cancel
// that hangs (up to the 5s cancelGrace) is abandoned after this bound and never
// delays the batch or the other instances.
const timeoutCancelJoinGrace = 300 * time.Millisecond

// commandTracker records SSM command IDs that have been dispatched but are not
// yet known to be finished, so they can be cancelled on timeout or interrupt.
// Ownership is handed over exactly once: either the batch claims an ID via
// claimCancellation, or the worker that registered it keeps responsibility.
// A command dispatched after the batch has claimed (its SendCommand returned
// during the interrupt) is reported back to the worker by add, which then
// cancels it itself — so nothing is left running.
type commandTracker struct {
	mu      sync.Mutex
	ids     map[int]string
	claimed bool
}

func newCommandTracker() *commandTracker {
	return &commandTracker{ids: make(map[int]string)}
}

// add registers slot i's command. It returns false when the batch has already
// claimed cancellation, in which case the caller owns cancelling this command.
func (t *commandTracker) add(i int, commandID string) (keep bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.claimed {
		return false
	}
	t.ids[i] = commandID
	return true
}

// take removes and returns slot i's in-flight command for the caller to
// cancel. After claimCancellation it returns nothing, because the batch owns
// whatever is still in flight.
func (t *commandTracker) take(i int) (id string, ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.claimed {
		return "", false
	}
	id, ok = t.ids[i]
	if !ok {
		return "", false
	}
	delete(t.ids, i)
	return id, true
}

// claimCancellation takes ownership of every command still tracked and returns
// them so the batch can cancel them on a best-effort basis.
func (t *commandTracker) claimCancellation() map[int]string {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.claimed = true
	out := make(map[int]string, len(t.ids))
	for i, id := range t.ids {
		out[i] = id
	}
	t.ids = make(map[int]string)
	return out
}

// RunCommandOnInstances runs a command on every instance in parallel and
// returns one TargetResult per instance, in the same order as instances.
// commandFor builds the command for each target so callers can apply
// platform-specific quoting. onDone, if non-nil, is called exactly once per
// instance as soon as that instance's outcome is final; calls are serialised so
// onDone need not be safe for concurrent use.
//
// At most concurrency commands are in flight at once; zero or less means
// unlimited. A failure or timeout on one instance does not cancel the others.
//
// If ctx is cancelled (for example the user pressed Ctrl-C), instances whose
// command has not been dispatched yet are reported as cancelled without sending
// anything, commands that were already dispatched are cancelled on a
// best-effort basis, and the function returns within interruptHardBudget with
// one definite outcome per instance.
func RunCommandOnInstances(ctx context.Context, client RunAPI, instances []InstanceInfo, commandFor func(TargetInfo) []string, timeout time.Duration, concurrency int, onDone func(TargetResult)) []TargetResult {
	n := len(instances)
	if n == 0 {
		return []TargetResult{}
	}

	// Seed every slot with a definite "cancelled before start" outcome so no
	// code path can ever return an empty or zero-outcome entry.
	results := make([]TargetResult, n)
	for i, inst := range instances {
		results[i] = TargetResult{Instance: inst, Outcome: OutcomeCancelled, Err: errNotStarted}
	}

	workers := concurrency
	if workers <= 0 || workers > n {
		workers = n
	}

	// stateMu guards the result table. onDone is invoked while it is held so a
	// callback can never fire after the batch has returned: finalResults sets
	// every slot finished under the same lock before returning, so a late
	// worker either reports first or is ignored. This also serialises onDone,
	// which is what lets callers use a non-thread-safe writer.
	var (
		stateMu  sync.Mutex
		finished = make([]bool, n)
	)
	// complete records an instance's final result exactly once. A late write
	// from an abandoned worker is ignored, so each instance yields one entry.
	complete := func(i int, r TargetResult) {
		stateMu.Lock()
		defer stateMu.Unlock()
		if finished[i] {
			return
		}
		finished[i] = true
		results[i] = r
		if onDone != nil {
			onDone(r)
		}
	}

	tracker := newCommandTracker()
	var next atomic.Int64
	var workersWG sync.WaitGroup
	// timeoutCancels tracks best-effort cancels launched by workers whose
	// command timed out. They run outside the worker's concurrency slot.
	var timeoutCancels sync.WaitGroup

	for w := 0; w < workers; w++ {
		workersWG.Add(1)
		go func() {
			defer workersWG.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				// Checked before dispatch: an interrupted batch must not start
				// new remote commands.
				if ctx.Err() != nil {
					return
				}

				inst := instances[i]
				target := inst.TargetInfo()

				// Registered before dispatch: if the run is interrupted after the
				// command was sent, the batch can still cancel it. If the batch
				// already claimed cancellations (it interrupted while this
				// SendCommand was in flight), the worker cancels it itself.
				var (
					sentID    string
					sentMu    sync.Mutex
					batchOwns bool
				)
				res, err := runCommandForTarget(ctx, client, target, commandFor(target), timeout, runHooks{
					onSent: func(commandID string) {
						sentMu.Lock()
						sentID = commandID
						sentMu.Unlock()
						if !tracker.add(i, commandID) {
							sentMu.Lock()
							batchOwns = true
							sentMu.Unlock()
						}
					},
					// Cancel outside the worker so a slow CancelCommand never
					// holds a concurrency slot other instances could use.
					cancelOnTimeout: false,
				})
				outcome := classifyResult(res, err)
				complete(i, TargetResult{Instance: inst, Result: res, Err: err, Outcome: outcome})

				commandID, own := tracker.take(i)
				if own {
					// Success and plain failure are terminal; nothing to cancel.
					if outcome == OutcomeSuccess || outcome == OutcomeFailure {
						continue
					}
				} else {
					// Nothing tracked: either no command was sent, or the batch
					// already owns the cancel. Only the latter needs this worker
					// to cancel commands it dispatched during the interrupt.
					sentMu.Lock()
					dispatched := sentID != ""
					owned := batchOwns
					sentMu.Unlock()
					if !dispatched || !owned {
						continue
					}
					commandID = sentID
				}
				timeoutCancels.Add(1)
				go func(instanceID, commandID string) {
					defer timeoutCancels.Done()
					cancelCommandWithGrace(ctx, client, commandID, instanceID, cancelGrace)
				}(inst.InstanceID, commandID)
			}
		}()
	}

	allDone := make(chan struct{})
	go func() {
		workersWG.Wait()
		close(allDone)
	}()

	select {
	case <-allDone:
		// Every instance finished on its own. Give best-effort timeout
		// cancellations a bounded chance to complete; results are already
		// final, so this only makes cancellation observable, never late.
		waitGroup(&timeoutCancels, timeoutCancelJoinGrace)
		return finalResults(results, finished, n, &stateMu, onDone)
	case <-ctx.Done():
	}

	// Interrupted: take ownership of every command still in flight and cancel
	// it, while giving workers their bounded grace to notice cancellation.
	interruptAt := time.Now()
	cancelDeadline := interruptAt.Add(interruptCancelPhase)

	var interruptCancels sync.WaitGroup
	if snap := tracker.claimCancellation(); len(snap) > 0 {
		cctx, stop := context.WithDeadline(context.WithoutCancel(ctx), cancelDeadline)
		defer stop()
		for idx, commandID := range snap {
			interruptCancels.Add(1)
			go func(instanceID, commandID string) {
				defer interruptCancels.Done()
				cancelCommandWithGrace(cctx, client, commandID, instanceID, time.Until(cancelDeadline))
			}(instances[idx].InstanceID, commandID)
		}
	}

	select {
	case <-allDone:
	case <-time.After(time.Until(interruptAt.Add(interruptWorkerGrace))):
	}

	// Return by the hard budget even if a cancellation call is still hanging.
	waitGroup(&interruptCancels, time.Until(interruptAt.Add(interruptCancelPhase)))

	return finalResults(results, finished, n, &stateMu, onDone)
}

// finalResults locks the result table, fills in any slot whose worker never
// completed, and returns a copy that is safe to read while abandoned workers
// wind down. Unfinished slots become cancelled/not-started entries; onDone is
// invoked for them under the same lock, so no callback fires after return.
func finalResults(results []TargetResult, finished []bool, n int, mu *sync.Mutex, onDone func(TargetResult)) []TargetResult {
	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < n; i++ {
		if finished[i] {
			continue
		}
		finished[i] = true
		results[i] = TargetResult{Instance: results[i].Instance, Outcome: OutcomeCancelled, Err: errNotStarted}
		if onDone != nil {
			onDone(results[i])
		}
	}
	out := make([]TargetResult, n)
	copy(out, results)
	return out
}

// waitGroup waits for wg, giving up after d. A non-positive d means do not
// wait at all.
func waitGroup(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	if d <= 0 {
		select {
		case <-done:
		default:
		}
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

// classifyResult maps a run's result/error pair onto its terminal outcome.
func classifyResult(res *Result, err error) Outcome {
	if err == nil {
		if res != nil && res.ExitCode != 0 {
			return OutcomeFailure
		}
		return OutcomeSuccess
	}

	var te *TimeoutError
	if errors.As(err, &te) {
		return OutcomeTimeout
	}

	var se *StatusError
	if errors.As(err, &se) {
		switch se.Status {
		case types.CommandInvocationStatusTimedOut:
			return OutcomeTimeout
		case types.CommandInvocationStatusCancelled, types.CommandInvocationStatusCancelling:
			return OutcomeCancelled
		default:
			return OutcomeFailure
		}
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return OutcomeCancelled
	}
	return OutcomeFailure
}
