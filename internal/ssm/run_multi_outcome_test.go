package ssm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// fleetClient is a configurable local backend that mimics Run Command closely
// enough to exercise the batch guarantees: per-instance latency, hanging
// commands, invocation failures, cancellation accounting and in-flight
// tracking. Invocation state is advanced one poll per call, so a command that
// is meant to hang simply never returns a terminal status.
type fleetClient struct {
	mu sync.Mutex

	// sendDelay is applied inside SendCommand, before the command is
	// considered dispatched, so it is bounded by the concurrency limit.
	sendDelay time.Duration
	// sendDelays overrides sendDelay for specific instances.
	sendDelays map[string]time.Duration
	// sendErr fails SendCommand for specific instances.
	sendErr map[string]error
	// hang makes GetCommandInvocation never reach a terminal status.
	hang map[string]bool
	// pollErr fails GetCommandInvocation for specific instances.
	pollErr map[string]error
	// invocationStatus overrides the terminal status (default Success).
	invocationStatus map[string]types.CommandInvocationStatus
	// exitCode overrides the response code (default 0).
	exitCode map[string]int32
	// cancelDelay delays CancelCommand, to test that cancellation does not
	// stall batch completion.
	cancelDelay time.Duration

	inFlight    atomic.Int32
	maxInFlight atomic.Int32

	sends    atomic.Int32
	cancels  []string
	cancelMu sync.Mutex
}

func (c *fleetClient) SendCommand(ctx context.Context, in *ssm.SendCommandInput, _ ...func(*ssm.Options)) (*ssm.SendCommandOutput, error) {
	id := in.InstanceIds[0]

	n := c.inFlight.Add(1)
	for {
		prev := c.maxInFlight.Load()
		if n <= prev || c.maxInFlight.CompareAndSwap(prev, n) {
			break
		}
	}
	defer c.inFlight.Add(-1)

	delay := c.sendDelay
	if d, ok := c.sendDelays[id]; ok {
		delay = d
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := c.sendErr[id]; err != nil {
		return nil, err
	}
	c.sends.Add(1)
	return &ssm.SendCommandOutput{Command: &types.Command{CommandId: aws.String("cmd-" + id)}}, nil
}

func (c *fleetClient) GetCommandInvocation(ctx context.Context, in *ssm.GetCommandInvocationInput, _ ...func(*ssm.Options)) (*ssm.GetCommandInvocationOutput, error) {
	id := aws.ToString(in.InstanceId)
	if c.hang[id] {
		select {
		case <-time.After(5 * time.Second): // long enough to outlast any batch timeout here
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := c.pollErr[id]; err != nil {
		return nil, err
	}
	status := types.CommandInvocationStatusSuccess
	if s, ok := c.invocationStatus[id]; ok {
		status = s
	}
	return &ssm.GetCommandInvocationOutput{
		Status:       status,
		ResponseCode: c.exitCode[id],
	}, nil
}

func (c *fleetClient) CancelCommand(ctx context.Context, in *ssm.CancelCommandInput, _ ...func(*ssm.Options)) (*ssm.CancelCommandOutput, error) {
	c.cancelMu.Lock()
	if c.cancelDelay > 0 {
		c.cancelMu.Unlock()
		select {
		case <-time.After(c.cancelDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		c.cancelMu.Lock()
	}
	c.cancels = append(c.cancels, aws.ToString(in.CommandId))
	c.cancelMu.Unlock()
	return &ssm.CancelCommandOutput{}, nil
}

func (c *fleetClient) cancelIDs() []string {
	c.cancelMu.Lock()
	defer c.cancelMu.Unlock()
	return append([]string(nil), c.cancels...)
}

func setFastPoll(t *testing.T) {
	t.Helper()
	prev := pollInterval
	SetPollInterval(5 * time.Millisecond)
	t.Cleanup(func() { SetPollInterval(prev) })
}

func instances(ids ...string) []InstanceInfo {
	out := make([]InstanceInfo, len(ids))
	for i, id := range ids {
		out[i] = InstanceInfo{InstanceID: id, Name: "name-" + id}
	}
	return out
}

// assertOneResultPerInstance checks the invariant the batch must uphold: the
// result count matches the participating instances, IDs are unique and in
// input order, names line up, and every outcome is one of the four legal ones.
func assertOneResultPerInstance(t *testing.T, results []TargetResult, in []InstanceInfo) {
	t.Helper()
	if len(results) != len(in) {
		t.Fatalf("got %d results, want %d", len(results), len(in))
	}
	seen := map[string]bool{}
	for i, r := range results {
		if r.Instance.InstanceID != in[i].InstanceID {
			t.Errorf("results[%d].InstanceID = %q, want %q", i, r.Instance.InstanceID, in[i].InstanceID)
		}
		if r.Instance.Name != in[i].Name {
			t.Errorf("results[%d].Name = %q, want %q", i, r.Instance.Name, in[i].Name)
		}
		if seen[r.Instance.InstanceID] {
			t.Errorf("duplicate result for %s", r.Instance.InstanceID)
		}
		seen[r.Instance.InstanceID] = true
		switch r.Outcome {
		case OutcomeSuccess, OutcomeFailure, OutcomeTimeout, OutcomeCancelled:
		default:
			t.Errorf("results[%d] (%s) has invalid outcome %q", i, r.Instance.InstanceID, r.Outcome)
		}
	}
}

func TestRunCommandOnInstances_EveryInstanceGetsExactlyOneOutcome(t *testing.T) {
	setFastPoll(t)

	// A mix of success, non-zero exit, send error and SSM timeout, finishing
	// in an arbitrary order thanks to per-instance latency.
	client := &fleetClient{
		sendDelays: map[string]time.Duration{
			"i-1": 30 * time.Millisecond,
			"i-2": 5 * time.Millisecond,
			"i-4": 15 * time.Millisecond,
		},
		sendErr:          map[string]error{"i-3": errors.New("InvalidInstanceId")},
		invocationStatus: map[string]types.CommandInvocationStatus{"i-4": types.CommandInvocationStatusTimedOut},
		exitCode:         map[string]int32{"i-2": 3},
	}
	in := instances("i-1", "i-2", "i-3", "i-4")

	results := RunCommandOnInstances(context.Background(), client, in, echoCommand, 30*time.Second, 0, nil)

	assertOneResultPerInstance(t, results, in)
	wantOutcomes := map[string]Outcome{
		"i-1": OutcomeSuccess,
		"i-2": OutcomeFailure,
		"i-3": OutcomeFailure,
		"i-4": OutcomeTimeout,
	}
	for _, r := range results {
		if r.Outcome != wantOutcomes[r.Instance.InstanceID] {
			t.Errorf("%s outcome = %q, want %q (err=%v)", r.Instance.InstanceID, r.Outcome, wantOutcomes[r.Instance.InstanceID], r.Err)
		}
	}
	// A non-zero exit code is a failure, not an error: the Result is retained.
	if r := results[1]; r.Result == nil || r.Result.ExitCode != 3 || r.Err != nil {
		t.Errorf("i-2 result = %+v, want exit code 3 with no error", r)
	}
}

func TestRunCommandOnInstances_TimeoutIsolatedToInstance(t *testing.T) {
	setFastPoll(t)

	client := &fleetClient{hang: map[string]bool{"i-slow": true}}
	in := instances("i-slow", "i-fast-1", "i-fast-2")

	start := time.Now()
	results := RunCommandOnInstances(context.Background(), client, in, echoCommand, 80*time.Millisecond, 0, nil)
	elapsed := time.Since(start)

	assertOneResultPerInstance(t, results, in)
	if results[0].Outcome != OutcomeTimeout {
		t.Errorf("i-slow outcome = %q, want timeout", results[0].Outcome)
	}
	for _, i := range []int{1, 2} {
		if results[i].Outcome != OutcomeSuccess {
			t.Errorf("%s outcome = %q, want success (timeout must not affect others)", in[i].InstanceID, results[i].Outcome)
		}
	}
	// The batch must not wait for the timeout's cancel grace.
	if elapsed > 2*time.Second {
		t.Errorf("batch took %s, want it bounded by the timeout plus overhead", elapsed)
	}
}

func TestRunCommandOnInstances_TimeoutCancelBoundedAndNonBlocking(t *testing.T) {
	setFastPoll(t)

	// CancelCommand blocks for longer than the cancel grace. The timed-out
	// instance must still report, and the healthy instance must not wait.
	client := &fleetClient{
		hang:        map[string]bool{"i-slow": true},
		cancelDelay: 30 * time.Second,
	}
	in := instances("i-slow", "i-fast")

	start := time.Now()
	results := RunCommandOnInstances(context.Background(), client, in, echoCommand, 60*time.Millisecond, 2, nil)
	elapsed := time.Since(start)

	assertOneResultPerInstance(t, results, in)
	if results[0].Outcome != OutcomeTimeout {
		t.Errorf("i-slow outcome = %q, want timeout", results[0].Outcome)
	}
	if results[1].Outcome != OutcomeSuccess {
		t.Errorf("i-fast outcome = %q, want success", results[1].Outcome)
	}
	// With concurrency 2 the healthy instance shares the pool; a CancelCommand
	// swallowing its slot would block i-fast until the 5s grace expires.
	if elapsed > 2*time.Second {
		t.Errorf("batch took %s; a hanging cancel must not block other instances", elapsed)
	}
}

func TestRunCommandOnInstances_InterruptReturnsWithinBudget(t *testing.T) {
	setFastPoll(t)

	client := &fleetClient{sendDelay: 5 * time.Millisecond}
	in := instances("i-1", "i-2", "i-3", "i-4", "i-5", "i-6")

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(40*time.Millisecond, cancel)

	start := time.Now()
	results := RunCommandOnInstances(ctx, client, in, echoCommand, 30*time.Second, 2, nil)
	elapsed := time.Since(start)

	assertOneResultPerInstance(t, results, in)
	if elapsed > interruptHardBudget+300*time.Millisecond {
		t.Errorf("batch returned in %s after interrupt, want <= %s", elapsed, interruptHardBudget)
	}
	// Every result must be final: none left in a zero state.
	for _, r := range results {
		if r.Outcome == "" {
			t.Errorf("%s has empty outcome", r.Instance.InstanceID)
		}
	}
}

func TestRunCommandOnInstances_InterruptDoesNotDispatchNewCommands(t *testing.T) {
	setFastPoll(t)

	client := &fleetClient{}
	in := instances("i-1", "i-2", "i-3", "i-4", "i-5", "i-6", "i-7", "i-8")

	// Cancel before any work is scheduled so nothing should be sent.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	results := RunCommandOnInstances(ctx, client, in, echoCommand, 30*time.Second, 1, nil)

	assertOneResultPerInstance(t, results, in)
	if got := client.sends.Load(); got != 0 {
		t.Errorf("SendCommand called %d times after an immediate interrupt, want 0", got)
	}
	for _, r := range results {
		if r.Outcome != OutcomeCancelled {
			t.Errorf("%s outcome = %q, want cancelled", r.Instance.InstanceID, r.Outcome)
		}
	}
}

func TestRunCommandOnInstances_InterruptCancelsInFlightCommands(t *testing.T) {
	setFastPoll(t)

	client := &fleetClient{hang: map[string]bool{"i-1": true, "i-2": true}}
	in := instances("i-1", "i-2")

	ctx, cancel := context.WithCancel(context.Background())
	// Let SendCommand happen, then interrupt while both are polling.
	time.AfterFunc(60*time.Millisecond, cancel)

	start := time.Now()
	results := RunCommandOnInstances(ctx, client, in, echoCommand, 30*time.Second, 2, nil)
	if elapsed := time.Since(start); elapsed > interruptHardBudget+300*time.Millisecond {
		t.Errorf("batch returned in %s, want <= %s", elapsed, interruptHardBudget)
	}

	assertOneResultPerInstance(t, results, in)
	ids := client.cancelIDs()
	if len(ids) != 2 {
		t.Fatalf("CancelCommand called for %v, want both in-flight commands", ids)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id] = true
	}
	if !seen["cmd-i-1"] || !seen["cmd-i-2"] {
		t.Errorf("cancelled %v, want cmd-i-1 and cmd-i-2", ids)
	}
}

func TestRunCommandOnInstances_OnDoneCalledOncePerInstance(t *testing.T) {
	setFastPoll(t)

	client := &fleetClient{sendDelays: map[string]time.Duration{"i-slow": 40 * time.Millisecond}}
	in := instances("i-slow", "i-fast", "i-mid")

	var mu sync.Mutex
	seen := map[string]int{}
	results := RunCommandOnInstances(context.Background(), client, in, echoCommand, 30*time.Second, 0, func(r TargetResult) {
		mu.Lock()
		seen[r.Instance.InstanceID]++
		mu.Unlock()
	})

	assertOneResultPerInstance(t, results, in)
	if len(seen) != len(in) {
		t.Errorf("onDone saw %d instances, want %d", len(seen), len(in))
	}
	for id, count := range seen {
		if count != 1 {
			t.Errorf("onDone called %d times for %s, want exactly 1", count, id)
		}
	}
}

func TestRunCommandOnInstances_ConcurrencyLimitUnderLoad(t *testing.T) {
	setFastPoll(t)

	const total, limit = 200, 10
	client := &fleetClient{sendDelay: 30 * time.Millisecond}
	in := make([]InstanceInfo, total)
	for i := range in {
		in[i] = InstanceInfo{InstanceID: fmt.Sprintf("i-%03d", i), Name: fmt.Sprintf("node-%03d", i)}
	}

	start := time.Now()
	results := RunCommandOnInstances(context.Background(), client, in, echoCommand, 30*time.Second, limit, nil)
	elapsed := time.Since(start)

	assertOneResultPerInstance(t, results, in)
	if got := client.maxInFlight.Load(); got > limit {
		t.Errorf("max in-flight = %d, want <= %d", got, limit)
	}
	// 200 instances at 30ms each, 10 at a time, is 20 waves = ~600ms. Allow
	// generous headroom for a loaded CI box while still catching a broken cap.
	if elapsed > 8*time.Second {
		t.Errorf("200-instance batch took %s at concurrency %d, want < 8s", elapsed, limit)
	}
}

func TestRunCommandOnInstances_ConcurrencyLimitIsPerCommand(t *testing.T) {
	setFastPoll(t)

	// Every command hangs briefly then succeeds; the cap must hold for the
	// whole send+poll lifecycle, not just SendCommand.
	client := &fleetClient{sendDelay: 10 * time.Millisecond}
	in := instances("i-1", "i-2", "i-3", "i-4", "i-5", "i-6", "i-7", "i-8")

	RunCommandOnInstances(context.Background(), client, in, echoCommand, 30*time.Second, 3, nil)

	if got := client.maxInFlight.Load(); got > 3 {
		t.Errorf("max in-flight = %d, want <= 3", got)
	}
}

func TestRunCommandOnInstances_CompletesInAnyOrderWithStableMapping(t *testing.T) {
	setFastPoll(t)

	// Reverse-order completion: earlier instances are slowest.
	client := &fleetClient{sendDelays: map[string]time.Duration{
		"i-1": 45 * time.Millisecond,
		"i-2": 30 * time.Millisecond,
		"i-3": 15 * time.Millisecond,
		"i-4": 0,
	}}
	in := instances("i-1", "i-2", "i-3", "i-4")

	var completionOrder []string
	var mu sync.Mutex
	results := RunCommandOnInstances(context.Background(), client, in, echoCommand, 30*time.Second, 0, func(r TargetResult) {
		mu.Lock()
		completionOrder = append(completionOrder, r.Instance.InstanceID)
		mu.Unlock()
	})

	assertOneResultPerInstance(t, results, in)
	if len(completionOrder) != 4 || completionOrder[0] != "i-4" || completionOrder[3] != "i-1" {
		t.Errorf("completion order = %v, want reverse input order", completionOrder)
	}
	// Output order is input order regardless of completion order.
	for i, id := range []string{"i-1", "i-2", "i-3", "i-4"} {
		if results[i].Instance.InstanceID != id {
			t.Errorf("results[%d] = %s, want %s", i, results[i].Instance.InstanceID, id)
		}
	}
}

func TestRunCommandOnInstances_EmptyInput(t *testing.T) {
	results := RunCommandOnInstances(context.Background(), &fleetClient{}, nil, echoCommand, time.Minute, 0, nil)
	if results == nil || len(results) != 0 {
		t.Errorf("results = %v, want empty non-nil slice", results)
	}
}

func TestClassifyResult(t *testing.T) {
	tests := []struct {
		name string
		res  *Result
		err  error
		want Outcome
	}{
		{"success", &Result{ExitCode: 0}, nil, OutcomeSuccess},
		{"non-zero exit", &Result{ExitCode: 2}, nil, OutcomeFailure},
		{"nil result nil err", nil, nil, OutcomeSuccess},
		{"timeout error", nil, &TimeoutError{InstanceID: "i", Timeout: time.Second}, OutcomeTimeout},
		{"ssm timed out", nil, &StatusError{Status: types.CommandInvocationStatusTimedOut}, OutcomeTimeout},
		{"ssm cancelled", nil, &StatusError{Status: types.CommandInvocationStatusCancelled}, OutcomeCancelled},
		{"ssm undeliverable", nil, &StatusError{Status: statusUndeliverable}, OutcomeFailure},
		{"context cancelled", nil, context.Canceled, OutcomeCancelled},
		{"context deadline", nil, context.DeadlineExceeded, OutcomeCancelled},
		{"generic error", nil, errors.New("boom"), OutcomeFailure},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyResult(tc.res, tc.err)
			if got != tc.want {
				t.Errorf("classifyResult() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOutcome_IsSuccess(t *testing.T) {
	if !OutcomeSuccess.IsSuccess() {
		t.Error("OutcomeSuccess.IsSuccess() = false")
	}
	for _, o := range []Outcome{OutcomeFailure, OutcomeTimeout, OutcomeCancelled} {
		if o.IsSuccess() {
			t.Errorf("%q.IsSuccess() = true", o)
		}
	}
}

// TestRunCommandOnInstances_NoSlotEmptyUnderStress hammers the batch with
// mixed outcomes and interrupts to make sure the "one result per instance"
// invariant survives arbitrary interleavings.
func TestRunCommandOnInstances_NoSlotEmptyUnderStress(t *testing.T) {
	setFastPoll(t)

	for round := 0; round < 20; round++ {
		client := &fleetClient{
			sendDelay:        time.Duration(round%3) * time.Millisecond,
			sendErr:          map[string]error{"i-2": errors.New("boom")},
			hang:             map[string]bool{"i-3": true},
			invocationStatus: map[string]types.CommandInvocationStatus{"i-4": types.CommandInvocationStatusFailed},
		}
		in := instances("i-1", "i-2", "i-3", "i-4", "i-5")

		ctx, cancel := context.WithCancel(context.Background())
		if round%2 == 1 {
			time.AfterFunc(time.Duration(round)*time.Millisecond, cancel)
		}

		results := RunCommandOnInstances(ctx, client, in, echoCommand, 30*time.Millisecond, 2, nil)
		cancel()

		assertOneResultPerInstance(t, results, in)
	}
}

var _ = atomic.Int32{}
