package ssm

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

// latencyClient models a backend with a fixed per-command latency and tracks
// how many commands are in flight at once. It is the "locally controllable
// simulated backend" used to measure the concurrency cap and P95 latency.
// Per-instance completion times are captured by the batch's onDone callback,
// which fires exactly when an instance's outcome becomes final.
type latencyClient struct {
	perCommand time.Duration

	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (c *latencyClient) SendCommand(ctx context.Context, in *ssm.SendCommandInput, _ ...func(*ssm.Options)) (*ssm.SendCommandOutput, error) {
	id := in.InstanceIds[0]

	n := c.inFlight.Add(1)
	for {
		prev := c.maxInFlight.Load()
		if n <= prev || c.maxInFlight.CompareAndSwap(prev, n) {
			break
		}
	}
	defer c.inFlight.Add(-1)

	if c.perCommand > 0 {
		select {
		case <-time.After(c.perCommand):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &ssm.SendCommandOutput{Command: &types.Command{CommandId: aws.String("cmd-" + id)}}, nil
}

func (c *latencyClient) GetCommandInvocation(_ context.Context, in *ssm.GetCommandInvocationInput, _ ...func(*ssm.Options)) (*ssm.GetCommandInvocationOutput, error) {
	// Terminal on the first poll: latency lives in SendCommand.
	return &ssm.GetCommandInvocationOutput{
		Status:       types.CommandInvocationStatusSuccess,
		ResponseCode: 0,
	}, nil
}

func percentile(ds []time.Duration, p float64) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	idx := int(float64(len(ds)-1) * p)
	return ds[idx]
}

// TestBatch_200Instances_Concurrency10_P95Under8s is the acceptance test for
// the fleet behaviour: with 200 instances and a concurrency cap of 10, no more
// than 10 commands are ever in flight and the batch's P95 completion time stays
// under 8 seconds against the local simulated backend.
func TestBatch_200Instances_Concurrency10_P95Under8s(t *testing.T) {
	setFastPoll(t)

	const total, limit = 200, 10
	const perCommand = 20 * time.Millisecond

	client := &latencyClient{perCommand: perCommand}
	in := make([]InstanceInfo, total)
	for i := range in {
		in[i] = InstanceInfo{
			InstanceID: fmt.Sprintf("i-%04d", i),
			Name:       fmt.Sprintf("node-%04d", i),
		}
	}

	var (
		doneMu     sync.Mutex
		batchStart = time.Now()
		durations  []time.Duration
	)
	onDone := func(TargetResult) {
		doneMu.Lock()
		durations = append(durations, time.Since(batchStart))
		doneMu.Unlock()
	}

	results := RunCommandOnInstances(context.Background(), client, in, echoCommand, 30*time.Second, limit, onDone)
	wall := time.Since(batchStart)

	assertOneResultPerInstance(t, results, in)
	for _, r := range results {
		if r.Outcome != OutcomeSuccess {
			t.Fatalf("%s outcome = %q, want success", r.Instance.InstanceID, r.Outcome)
		}
	}

	if got := client.maxInFlight.Load(); got > limit {
		t.Errorf("max in-flight = %d, want <= %d (the cap must bound remote commands)", got, limit)
	}

	doneMu.Lock()
	snapshot := append([]time.Duration(nil), durations...)
	doneMu.Unlock()
	if len(snapshot) != total {
		t.Fatalf("recorded %d completion times, want %d", len(snapshot), total)
	}
	p95 := percentile(snapshot, 0.95)
	if p95 >= 8*time.Second {
		t.Errorf("P95 completion = %s, want < 8s", p95)
	}
	// Sanity: the theoretical lower bound is total/limit waves of perCommand.
	// The batch must not finish faster than the bound allows.
	lowerBound := time.Duration(total/limit) * perCommand
	if wall < lowerBound {
		t.Errorf("batch finished in %s, faster than the %s lower bound — latency model is wrong", wall, lowerBound)
	}
	t.Logf("200 instances @ concurrency %d: wall=%s P95=%s maxInFlight=%d lowerBound=%s",
		limit, wall, p95, client.maxInFlight.Load(), lowerBound)
}
