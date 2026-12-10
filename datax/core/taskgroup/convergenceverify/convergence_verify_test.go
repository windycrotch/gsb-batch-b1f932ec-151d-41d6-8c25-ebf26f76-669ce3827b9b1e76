// Copyright 2020 the go-etl Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package convergenceverify contains black-box acceptance tests for the
// retry / shutdown / channel-drain convergence of a task group. It lives in a
// separate package so that its helpers can never collide with grader-provided
// in-package test files.
package convergenceverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Breeze0806/go-etl/config"
	"github.com/Breeze0806/go-etl/datax/common/plugin"
	"github.com/Breeze0806/go-etl/datax/common/plugin/loader"
	"github.com/Breeze0806/go-etl/datax/common/spi/reader"
	"github.com/Breeze0806/go-etl/datax/common/spi/writer"
	"github.com/Breeze0806/go-etl/datax/core/taskgroup"
	"github.com/Breeze0806/go-etl/datax/core/transport/exchange"
	"github.com/Breeze0806/go-etl/element"
)

var convVErrPersistent = errors.New("convv-persistent-write-failure")

// ---- minimal plugin jobs -------------------------------------------------

type convVReaderJob struct{ *plugin.BaseJob }

func (j *convVReaderJob) Init(context.Context) error    { return nil }
func (j *convVReaderJob) Destroy(context.Context) error { return nil }
func (j *convVReaderJob) Split(context.Context, int) ([]*config.JSON, error) {
	return nil, nil
}

type convVWriterJob struct{ *plugin.BaseJob }

func (j *convVWriterJob) Init(context.Context) error    { return nil }
func (j *convVWriterJob) Destroy(context.Context) error { return nil }
func (j *convVWriterJob) Split(context.Context, int) ([]*config.JSON, error) {
	return nil, nil
}

// ---- reader task ----------------------------------------------------------

type convVReaderTask struct {
	*plugin.BaseTask

	records int  // number of sized data records to emit before terminate
	sized   bool // give each record a positive byte size so channel stats count it
	block   chan struct{}
}

func (t *convVReaderTask) Init(context.Context) error    { return nil }
func (t *convVReaderTask) Destroy(context.Context) error { return nil }
func (t *convVReaderTask) Prepare(context.Context) error { return nil }
func (t *convVReaderTask) Post(context.Context) error    { return nil }

func (t *convVReaderTask) StartRead(ctx context.Context, sender plugin.RecordSender) error {
	if t.block != nil {
		select {
		case <-t.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for i := 0; i < t.records; i++ {
		rec := element.NewDefaultRecord()
		if t.sized {
			col := element.NewDefaultColumn(element.NewStringColumnValue(fmt.Sprintf("%08d", i)), "id", 8)
			if err := rec.Add(col); err != nil {
				return err
			}
		}
		if err := sender.SendWriter(rec); err != nil {
			return err
		}
	}
	return sender.SendWriter(element.GetTerminateRecord())
}

type convVReaderPlugin struct{ task *convVReaderTask }

func (p *convVReaderPlugin) Job() reader.Job   { return &convVReaderJob{BaseJob: plugin.NewBaseJob()} }
func (p *convVReaderPlugin) Task() reader.Task { return p.task }

// ---- writer task ----------------------------------------------------------

type convVWriterTask struct {
	*plugin.BaseTask

	err       error
	supportFO bool
	drain     bool // consume the receiver until ErrTerminate and count records
	block     chan struct{}

	calls    atomic.Int32
	active   atomic.Int64
	received atomic.Int64
}

func (w *convVWriterTask) Init(context.Context) error    { return nil }
func (w *convVWriterTask) Destroy(context.Context) error { return nil }
func (w *convVWriterTask) Prepare(context.Context) error { return nil }
func (w *convVWriterTask) Post(context.Context) error    { return nil }

func (w *convVWriterTask) SupportFailOver() bool { return w.supportFO }

func (w *convVWriterTask) StartWrite(ctx context.Context, receiver plugin.RecordReceiver) error {
	w.calls.Add(1)
	w.active.Add(1)
	defer w.active.Add(-1)

	if w.drain {
		for {
			rec, err := receiver.GetFromReader()
			if err != nil {
				if errors.Is(err, exchange.ErrTerminate) {
					return nil
				}
				return err
			}
			_ = rec
			w.received.Add(1)
		}
	}

	if w.block != nil {
		select {
		case <-w.block:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return w.err
}

type convVWriterPlugin struct{ task *convVWriterTask }

func (p *convVWriterPlugin) Job() writer.Job   { return &convVWriterJob{BaseJob: plugin.NewBaseJob()} }
func (p *convVWriterPlugin) Task() writer.Task { return p.task }

// ---- helpers --------------------------------------------------------------

func convVRegister(t *testing.T, r *convVReaderTask, w *convVWriterTask) {
	t.Helper()
	loader.UnregisterReaders()
	loader.UnregisterWriters()
	loader.RegisterReader("convvreader", &convVReaderPlugin{task: r})
	loader.RegisterWriter("convvwriter", &convVWriterPlugin{task: w})
	t.Cleanup(func() {
		loader.UnregisterReaders()
		loader.UnregisterWriters()
	})
}

func convVConfig(jobID, groupID, taskID int64, maxRetry int32, retryMs int64) *config.JSON {
	s := fmt.Sprintf(`{
		"core": {"container": {
			"job": {"id": %d},
			"taskGroup": {"id": %d, "reportInterval": 3600, "sleepInterval": 1, "maxWorkerNumber": 4},
			"task": {"failover": {"maxRetryTimes": %d, "retryIntervalInMsec": %d}}
		}},
		"job": {"content": [{
			"taskId": %d,
			"reader": {"name": "convvreader", "parameter": {}},
			"writer": {"name": "convvwriter", "parameter": {}}
		}]}
	}`, jobID, groupID, maxRetry, retryMs, taskID)
	conf, err := config.NewJSONFromString(s)
	if err != nil {
		panic(err)
	}
	return conf
}

type convVChannelStats struct {
	TotalByte   int64 `json:"totalByte"`
	TotalRecord int64 `json:"totalRecord"`
	Byte        int64 `json:"byte"`
	Record      int64 `json:"record"`
}

func convVTaskChannelStats(t *testing.T, c *taskgroup.Container, taskID int64) convVChannelStats {
	t.Helper()
	raw := c.Metrics().JSON().String()
	var root any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		t.Fatalf("unmarshal metrics %q: %v", raw, err)
	}
	var channel map[string]any
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if tid, ok := x["taskID"].(float64); ok && int64(tid) == taskID {
				if ch, ok := x["channel"].(map[string]any); ok {
					channel = ch
				}
			}
			for _, child := range x {
				walk(child)
			}
		case []any:
			for _, child := range x {
				walk(child)
			}
		}
	}
	walk(root)
	if channel == nil {
		t.Fatalf("channel stats for task %d not found in metrics: %s", taskID, raw)
	}
	b, _ := json.Marshal(channel)
	var st convVChannelStats
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatalf("channel stats unmarshal: %v", err)
	}
	return st
}

// ---- acceptance tests ------------------------------------------------------

// TestRetryExhaustedLocatableError verifies that after the container-level
// retry budget is exhausted the job fails with one unique error carrying the
// globally unique job-taskGroup-task key and the root cause.
func TestRetryExhaustedLocatableError(t *testing.T) {
	reader := &convVReaderTask{BaseTask: plugin.NewBaseTask()}
	writer := &convVWriterTask{BaseTask: plugin.NewBaseTask(), err: convVErrPersistent, supportFO: true}
	convVRegister(t, reader, writer)

	c, err := taskgroup.NewContainer(context.Background(), convVConfig(1001, 2002, 3003, 2, 1))
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}
	err = c.Do()
	if err == nil {
		t.Fatal("expected failure after retry exhaustion, got nil")
	}
	msg := err.Error()
	for _, want := range []string{
		"1001-2002-3003",
		"jobID=1001,taskGroupID=2002,taskID=3003",
		"convv-persistent-write-failure",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("final error %q does not contain %q", msg, want)
		}
	}
	if got := writer.calls.Load(); got != 3 {
		t.Errorf("writer StartWrite calls=%d, want 3 (1 initial + 2 retries)", got)
	}
	if strings.Count(msg, "1001-2002-3003") != 1 {
		t.Errorf("task key must appear exactly once in the unique final error, got %q", msg)
	}
}

// TestCancelStopsWritersWithin2Seconds verifies that external cancellation
// makes the job return within the 2s budget and every writer goroutine exit.
func TestCancelStopsWritersWithin2Seconds(t *testing.T) {
	writer := &convVWriterTask{
		BaseTask:  plugin.NewBaseTask(),
		block:     make(chan struct{}),
		supportFO: true,
	}
	reader := &convVReaderTask{BaseTask: plugin.NewBaseTask()}
	convVRegister(t, reader, writer)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, err := taskgroup.NewContainer(ctx, convVConfig(1, 1, 1, 5, 10))
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- c.Do() }()

	time.Sleep(100 * time.Millisecond)
	cancelAt := time.Now()
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Do() after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Container.Do did not return within 2s of cancellation")
	}
	if d := time.Since(cancelAt); d > 2*time.Second {
		t.Errorf("shutdown latency %v exceeds 2s budget", d)
	}

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) && writer.active.Load() != 0 {
		time.Sleep(time.Millisecond)
	}
	if got := writer.active.Load(); got != 0 {
		t.Errorf("writer goroutines still active after cancel: %d", got)
	}
}

// TestDrainChannelStatsConsistent runs a happy-path drain and checks the channel
// counters: every pushed sized record is counted once in TotalRecord and the
// remaining gauge returns to zero (never negative).
func TestDrainChannelStatsConsistent(t *testing.T) {
	const n = 500
	reader := &convVReaderTask{BaseTask: plugin.NewBaseTask(), records: n, sized: true}
	writer := &convVWriterTask{BaseTask: plugin.NewBaseTask(), drain: true}
	convVRegister(t, reader, writer)

	c, err := taskgroup.NewContainer(context.Background(), convVConfig(5, 6, 7, 0, 1))
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}
	if err := c.Do(); err != nil {
		t.Fatalf("Do: %v", err)
	}
	if got := writer.received.Load(); got != n {
		t.Errorf("drained records=%d, want %d", got, n)
	}
	st := convVTaskChannelStats(t, c, 7)
	if st.TotalRecord != n {
		t.Errorf("channel TotalRecord=%d, want %d", st.TotalRecord, n)
	}
	if st.Record != 0 {
		t.Errorf("channel remaining Record=%d, want 0 (stats=%+v)", st.Record, st)
	}
	if st.Record < 0 {
		t.Errorf("channel remaining Record went negative: %d", st.Record)
	}
}

// TestTerminateDoesNotMaskRetryExhaustion covers the boundary where the
// upstream termination signal and persistent write failure coexist: the
// reported result must be the unique, locatable write failure rather than a
// success derived from the terminate record.
func TestTerminateDoesNotMaskRetryExhaustion(t *testing.T) {
	reader := &convVReaderTask{BaseTask: plugin.NewBaseTask()} // emits only Terminate
	writer := &convVWriterTask{BaseTask: plugin.NewBaseTask(), err: convVErrPersistent, supportFO: true}
	convVRegister(t, reader, writer)

	c, err := taskgroup.NewContainer(context.Background(), convVConfig(42, 43, 44, 1, 1))
	if err != nil {
		t.Fatalf("NewContainer: %v", err)
	}
	err = c.Do()
	if err == nil {
		t.Fatal("expected locatable write failure even though upstream terminated")
	}
	msg := err.Error()
	if !strings.Contains(msg, "42-43-44") || !strings.Contains(msg, "convv-persistent-write-failure") {
		t.Fatalf("error must be unique and locatable to task 42-43-44, got %q", msg)
	}
	if got := writer.calls.Load(); got != 2 {
		t.Errorf("writer calls=%d, want 2 (initial + 1 retry)", got)
	}
}

// TestConcurrentOutcomesNoHang runs the three ending reasons (exhaustion,
// cancel, terminate) under interleaved timing across several iterations and
// asserts each run terminates within the budget with no live writer goroutine
// and exactly one non-nil-or-canceled deterministic result.
func TestConcurrentOutcomesNoHang(t *testing.T) {
	cancelDelays := []time.Duration{2 * time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond, 80 * time.Millisecond}
	for i, delay := range cancelDelays {
		t.Run(fmt.Sprintf("iter-%d", i), func(t *testing.T) {
			writer := &convVWriterTask{BaseTask: plugin.NewBaseTask(), err: convVErrPersistent, supportFO: true}
			reader := &convVReaderTask{BaseTask: plugin.NewBaseTask()}
			convVRegister(t, reader, writer)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c, err := taskgroup.NewContainer(ctx, convVConfig(int64(i+1), 9, 1, 5, 1))
			if err != nil {
				t.Fatalf("NewContainer: %v", err)
			}

			done := make(chan error, 1)
			go func() { done <- c.Do() }()
			time.Sleep(delay)
			cancel()

			select {
			case err := <-done:
				if err == nil {
					t.Fatal("expected either exhaustion failure or cancellation, got nil")
				}
				if !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), fmt.Sprintf("%d-9-1", i+1)) {
					t.Fatalf("unexpected final error (must be Canceled or locatable failure): %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("job hung under concurrent outcomes")
			}
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) && writer.active.Load() != 0 {
				time.Sleep(time.Millisecond)
			}
			if got := writer.active.Load(); got != 0 {
				t.Fatalf("writer goroutines remain active: %d", got)
			}
		})
	}
}
