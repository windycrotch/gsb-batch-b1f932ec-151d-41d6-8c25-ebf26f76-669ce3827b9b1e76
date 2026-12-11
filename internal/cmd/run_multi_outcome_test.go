package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/spf13/cobra"

	"github.com/rhysmcneill/ssmctl/internal/app"
	"github.com/rhysmcneill/ssmctl/internal/config"
	"github.com/rhysmcneill/ssmctl/internal/output"
	ssmlib "github.com/rhysmcneill/ssmctl/internal/ssm"
)

// executeRunCmdWithContext is like executeRunCmdCapture but lets the caller
// supply a cancellable context, so interrupt behaviour can be exercised.
func executeRunCmdWithContext(ctx context.Context, a *app.App, args []string) (stdout, stderr string, err error) {
	var outBuf, errBuf bytes.Buffer
	root := &cobra.Command{Use: "ssmctl", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(runCmd())
	root.SetArgs(args)
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	a.Printer.Out = &outBuf
	err = root.ExecuteContext(context.WithValue(ctx, app.ContextKey{}, a))
	return outBuf.String(), errBuf.String(), err
}

// namedFleetApp builds an App with one online instance per ID and a per-instance
// SSM responder, so tests can mix outcomes across the fleet.
func namedFleetApp(t *testing.T, outputFormat string, ids []string, respond func(id string, in *awsssm.GetCommandInvocationInput) (*awsssm.GetCommandInvocationOutput, error)) *app.App {
	t.Helper()
	ssmlib.SetPollInterval(5 * time.Millisecond)
	t.Cleanup(func() { ssmlib.SetPollInterval(2 * time.Second) })

	instances := make([]types.InstanceInformation, len(ids))
	for i, id := range ids {
		instances[i] = types.InstanceInformation{
			InstanceId:   aws.String(id),
			PlatformType: types.PlatformTypeLinux,
			PingStatus:   types.PingStatusOnline,
		}
	}
	listClient := singlePageListClient(instances)

	ssmClient := &mockSSMCmdClient{
		sendCommandFn: func(_ context.Context, in *awsssm.SendCommandInput, _ ...func(*awsssm.Options)) (*awsssm.SendCommandOutput, error) {
			return &awsssm.SendCommandOutput{Command: &types.Command{CommandId: aws.String("cmd-" + in.InstanceIds[0])}}, nil
		},
		getCommandInvocationFn: func(_ context.Context, in *awsssm.GetCommandInvocationInput, _ ...func(*awsssm.Options)) (*awsssm.GetCommandInvocationOutput, error) {
			return respond(aws.ToString(in.InstanceId), in)
		},
	}

	return &app.App{
		Config:     &config.Config{Output: outputFormat, Timeout: 300 * time.Millisecond},
		SSMClient:  ssmClient,
		ListClient: listClient,
		Printer:    &output.Printer{Format: outputFormat},
	}
}

func TestRunCmd_JSON_HasOutcomeForEveryInstance(t *testing.T) {
	ids := []string{"i-1", "i-2", "i-3"}
	a := namedFleetApp(t, "json", ids, func(id string, _ *awsssm.GetCommandInvocationInput) (*awsssm.GetCommandInvocationOutput, error) {
		switch id {
		case "i-1":
			return &awsssm.GetCommandInvocationOutput{Status: types.CommandInvocationStatusSuccess, StandardOutputContent: aws.String("ok\n")}, nil
		case "i-2":
			return &awsssm.GetCommandInvocationOutput{Status: types.CommandInvocationStatusFailed, ResponseCode: 2}, nil
		default:
			return &awsssm.GetCommandInvocationOutput{Status: types.CommandInvocationStatusTimedOut, ResponseCode: -1}, nil
		}
	})

	stdout, _, err := executeRunCmdCapture(a, []string{"run", "--filter", "i-", "--", "uptime"})

	var exitErr *ExitCodeError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 1 {
		t.Fatalf("err = %v, want ExitCodeError{1}", err)
	}

	var raw []map[string]any
	if uerr := json.Unmarshal([]byte(stdout), &raw); uerr != nil {
		t.Fatalf("output is not a JSON array: %v\nraw: %s", uerr, stdout)
	}
	if len(raw) != len(ids) {
		t.Fatalf("array length = %d, want %d (one per participating instance)", len(raw), len(ids))
	}

	wantOutcome := map[string]string{"i-1": "success", "i-2": "failure", "i-3": "timeout"}
	seen := map[string]bool{}
	legal := map[string]bool{"success": true, "failure": true, "timeout": true, "cancelled": true}
	for _, obj := range raw {
		for _, key := range []string{"instance_id", "name", "outcome"} {
			if _, ok := obj[key]; !ok {
				t.Errorf("JSON object missing %q: %v", key, obj)
			}
		}
		id, _ := obj["instance_id"].(string)
		outcome, _ := obj["outcome"].(string)
		if !legal[outcome] {
			t.Errorf("%s has illegal outcome %q", id, outcome)
		}
		if seen[id] {
			t.Errorf("duplicate entry for %s", id)
		}
		seen[id] = true
		if want := wantOutcome[id]; outcome != want {
			t.Errorf("%s outcome = %q, want %q", id, outcome, want)
		}
	}
}

func TestRunCmd_JSON_AllSuccessExitsZero(t *testing.T) {
	ids := []string{"i-1", "i-2"}
	a := namedFleetApp(t, "json", ids, func(_ string, _ *awsssm.GetCommandInvocationInput) (*awsssm.GetCommandInvocationOutput, error) {
		return &awsssm.GetCommandInvocationOutput{Status: types.CommandInvocationStatusSuccess}, nil
	})

	stdout, _, err := executeRunCmdCapture(a, []string{"run", "--filter", "i-", "--", "true"})
	if err != nil {
		t.Fatalf("all-success batch returned error: %v", err)
	}

	var got []multiRunOutput
	if uerr := json.Unmarshal([]byte(stdout), &got); uerr != nil {
		t.Fatalf("invalid JSON: %v", uerr)
	}
	if len(got) != len(ids) {
		t.Fatalf("got %d results, want %d", len(got), len(ids))
	}
	for _, r := range got {
		if r.Outcome != string(ssmlib.OutcomeSuccess) {
			t.Errorf("%s outcome = %q, want success", r.InstanceID, r.Outcome)
		}
	}
}

func TestRunCmd_JSON_TimeoutExitMessage(t *testing.T) {
	ids := []string{"i-1", "i-2"}
	a := namedFleetApp(t, "json", ids, func(_ string, _ *awsssm.GetCommandInvocationInput) (*awsssm.GetCommandInvocationOutput, error) {
		return &awsssm.GetCommandInvocationOutput{Status: types.CommandInvocationStatusInProgress}, nil
	})
	a.Config.Timeout = 40 * time.Millisecond

	stdout, _, err := executeRunCmdCapture(a, []string{"run", "--filter", "i-", "--", "sleep", "120"})

	var exitErr *ExitCodeError
	if !errors.As(err, &exitErr) {
		t.Fatalf("err = %v, want ExitCodeError", err)
	}
	if !strings.Contains(exitErr.Error(), "timed out") {
		t.Errorf("exit message = %q, want it to name the timeout", exitErr.Error())
	}

	var got []multiRunOutput
	if uerr := json.Unmarshal([]byte(stdout), &got); uerr != nil {
		t.Fatalf("invalid JSON %q: %v", stdout, uerr)
	}
	if len(got) != len(ids) {
		t.Fatalf("got %d results, want %d", len(got), len(ids))
	}
	for _, r := range got {
		if r.Outcome != string(ssmlib.OutcomeTimeout) {
			t.Errorf("%s outcome = %q, want timeout", r.InstanceID, r.Outcome)
		}
	}
}

func TestRunCmd_Interrupt_ReportsEveryInstanceAndExitsNonZero(t *testing.T) {
	ids := []string{"i-1", "i-2", "i-3", "i-4", "i-5"}
	// Every command hangs, so only the interrupt can end the batch.
	a := namedFleetApp(t, "json", ids, func(_ string, _ *awsssm.GetCommandInvocationInput) (*awsssm.GetCommandInvocationOutput, error) {
		return &awsssm.GetCommandInvocationOutput{Status: types.CommandInvocationStatusInProgress}, nil
	})
	a.Config.Timeout = time.Minute

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(80*time.Millisecond, cancel)

	start := time.Now()
	stdout, _, err := executeRunCmdWithContext(ctx, a, []string{"run", "--filter", "i-", "--concurrency", "2", "--", "sleep", "600"})
	elapsed := time.Since(start)

	if elapsed > 2500*time.Millisecond {
		t.Errorf("interrupt took %s to return, want <= ~2s", elapsed)
	}

	var exitErr *ExitCodeError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 1 {
		t.Fatalf("err = %v, want ExitCodeError{1}", err)
	}

	var got []multiRunOutput
	if uerr := json.Unmarshal([]byte(stdout), &got); uerr != nil {
		t.Fatalf("invalid JSON %q: %v", stdout, uerr)
	}
	if len(got) != len(ids) {
		t.Fatalf("got %d results, want %d", len(got), len(ids))
	}
	seen := map[string]bool{}
	for _, r := range got {
		if seen[r.InstanceID] {
			t.Errorf("duplicate entry for %s", r.InstanceID)
		}
		seen[r.InstanceID] = true
		if r.Outcome != string(ssmlib.OutcomeCancelled) {
			t.Errorf("%s outcome = %q, want cancelled", r.InstanceID, r.Outcome)
		}
	}
	for _, id := range ids {
		if !seen[id] {
			t.Errorf("missing result for %s", id)
		}
	}
}

func TestBatchFailureMessage(t *testing.T) {
	tests := []struct {
		failed, timeouts, cancelled, total int
		want                               string
	}{
		{2, 0, 0, 5, "command failed on 2 of 5 instances"},
		{2, 2, 0, 5, "command timed out on 2 of 5 instances"},
		{3, 0, 3, 5, "command cancelled on 3 of 5 instances"},
		{4, 2, 2, 5, "command failed on 4 of 5 instances (2 timed out, 2 cancelled)"},
	}
	for _, tc := range tests {
		if got := batchFailureMessage(tc.failed, tc.timeouts, tc.cancelled, tc.total); got != tc.want {
			t.Errorf("batchFailureMessage(%d,%d,%d,%d) = %q, want %q", tc.failed, tc.timeouts, tc.cancelled, tc.total, got, tc.want)
		}
	}
}

func TestPrintPrefixedResult_TimeoutAndCancelledPrefix(t *testing.T) {
	inst := ssmlib.InstanceInfo{InstanceID: "i-1", Name: "api-1"}
	tests := []struct {
		outcome ssmlib.Outcome
		want    string
	}{
		{ssmlib.OutcomeFailure, "[api-1] error: boom"},
		{ssmlib.OutcomeTimeout, "[api-1] timeout: slow"},
		{ssmlib.OutcomeCancelled, "[api-1] cancelled: stopped"},
	}
	for _, tc := range tests {
		t.Run(string(tc.outcome), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := printPrefixedResult(&stdout, &stderr, ssmlib.TargetResult{
				Instance: inst,
				Outcome:  tc.outcome,
				Err:      errors.New(shortReason(tc.outcome)),
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("stderr = %q, want containing %q", stderr.String(), tc.want)
			}
		})
	}
}

func shortReason(o ssmlib.Outcome) string {
	switch o {
	case ssmlib.OutcomeTimeout:
		return "slow"
	case ssmlib.OutcomeCancelled:
		return "stopped"
	default:
		return "boom"
	}
}
