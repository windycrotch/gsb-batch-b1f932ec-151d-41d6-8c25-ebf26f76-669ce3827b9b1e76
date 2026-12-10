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

package taskgroup

import (
	"context"
	"fmt"
	"sync"

	"github.com/Breeze0806/go-etl/config"
	coreconst "github.com/Breeze0806/go-etl/datax/common/config/core"
	"github.com/Breeze0806/go-etl/datax/common/plugin/loader"
	"github.com/Breeze0806/go-etl/datax/common/spi/writer"
	"github.com/Breeze0806/go-etl/datax/core/taskgroup/runner"
	"github.com/Breeze0806/go-etl/datax/core/transport/channel"
	"github.com/Breeze0806/go-etl/datax/core/transport/exchange"
	"github.com/pingcap/errors"
	"go.uber.org/atomic"
)

type runnerResult struct {
	component string
	err       error
}

type taskExecer struct {
	// Err is the terminal outcome of the task. It is set exactly once when the
	// task reaches a definitive settlement (success or retry-exhausted failure)
	// and is read by the container when building the single job result.
	Err error

	taskConf     *config.JSON // Task JSON Configuration - Configuration for a task in JSON format
	taskID       int64        // Task ID - Unique identifier for the task
	jobID        int64        // Job ID - Unique identifier for the job
	taskGroupID  int64        // Task Group ID - Unique identifier for the task group
	ctx          context.Context
	key          string
	writerRunner runner.Runner // Write Runner - Component responsible for writing operations in the task
	readerRunner runner.Runner // Execute Runner - Component responsible for executing the main operations of the task
	exchanger    *exchange.RecordExchanger

	chanMu  sync.RWMutex
	channel *channel.Channel // Log Channel - Channel used for logging task-related information

	attemptCount *atomic.Int32 // Execution Count - Number of attempts started for the task

	// attemptMu protects attemptCancel for the currently running attempt.
	attemptMu     sync.Mutex
	attemptCancel context.CancelFunc
	// runnerWG tracks the reader/writer goroutines of the current attempt so
	// that Shutdown can wait for every writer to stop committing data.
	runnerWG sync.WaitGroup

	// outcome arbitration: a task reports exactly one terminal result.
	settleOnce  sync.Once
	terminalErr error
	settled     atomic.Bool
	interrupted atomic.Bool
}

// newTaskExecer - Creates a new task executor based on the context (ctx), task configuration (taskConf), prefix key (prefixKey),
// and attempt count (attemptCount). It will report an error if the task ID does not exist, or if the configured writer or reader does not exist.

func newTaskExecer(ctx context.Context, taskConf *config.JSON,
	jobID, taskGroupID int64, attemptCount int) (t *taskExecer, err error) {
	t = &taskExecer{
		taskConf:     taskConf,
		ctx:          ctx,
		jobID:        jobID,
		taskGroupID:  taskGroupID,
		attemptCount: atomic.NewInt32(int32(attemptCount)),
	}
	t.channel = channel.NewChannel(ctx, taskConf)

	t.taskID, err = taskConf.GetInt64(coreconst.TaskID)
	if err != nil {
		return nil, err
	}
	t.key = fmt.Sprintf("%v-%v-%v", jobID, taskGroupID, t.taskID)
	readName, writeName := "", ""
	readName, err = taskConf.GetString(coreconst.JobReaderName)
	if err != nil {
		return nil, err
	}

	writeName, err = taskConf.GetString(coreconst.JobWriterName)
	if err != nil {
		return nil, err
	}

	var readConf, writeConf *config.JSON
	readConf, err = taskConf.GetConfig(coreconst.JobReaderParameter)
	if err != nil {
		return nil, err
	}

	writeConf, err = taskConf.GetConfig(coreconst.JobWriterParameter)
	if err != nil {
		return nil, err
	}

	readTask, ok := loader.LoadReaderTask(readName)
	if !ok {
		return nil, errors.Errorf("reader task name (%v) does not exist", readName)
	}
	readTask.SetJobID(jobID)
	readTask.SetTaskGroupID(taskGroupID)
	readTask.SetTaskID(t.taskID)
	readTask.SetPluginJobConf(readConf)
	readTask.SetPeerPluginName(writeName)
	readTask.SetPeerPluginJobConf(writeConf)
	t.exchanger = exchange.NewRecordExchangerWithoutTransformer(t.channel)
	t.readerRunner = runner.NewReader(readTask, t.exchanger, t.key)

	writeTask, ok := loader.LoadWriterTask(writeName)
	if !ok {
		return nil, errors.Errorf("writer task name (%v) does not exist", writeName)
	}
	writeTask.SetJobID(jobID)
	writeTask.SetTaskGroupID(taskGroupID)
	writeTask.SetTaskID(t.taskID)
	writeTask.SetPluginJobConf(writeConf)
	writeTask.SetPeerPluginName(readName)
	writeTask.SetPeerPluginJobConf(readConf)
	t.writerRunner = runner.NewWriter(writeTask, t.exchanger, t.key)

	return
}

// Key - A keyword or identifier used in the context of the task
func (t *taskExecer) Key() string {
	return t.key
}

// AttemptCount - Number of attempts started for the task
func (t *taskExecer) AttemptCount() int32 {
	return t.attemptCount.Load()
}

// Settled reports whether the task has reached its single terminal outcome.
func (t *taskExecer) Settled() bool {
	return t.settled.Load()
}

// TerminalErr returns the definitive terminal error (nil for success).
func (t *taskExecer) TerminalErr() error {
	return t.terminalErr
}

// markInterrupted records that the current execution was stopped by external
// cancellation before a terminal settlement was reached.
func (t *taskExecer) markInterrupted() {
	t.interrupted.Store(true)
}

// WasInterrupted reports whether cancellation interrupted an unfinished attempt.
func (t *taskExecer) WasInterrupted() bool {
	return t.interrupted.Load()
}

// settle records the unique terminal outcome of the task. The first call wins;
// concurrent termination signals cannot produce two competing final errors.
func (t *taskExecer) settle(err error) {
	t.settleOnce.Do(func() {
		t.terminalErr = err
		t.Err = err
		t.settled.Store(true)
	})
}

// locatableError wraps a component error with the globally unique task key and
// the numeric job/task-group/task coordinates so that the final message can
// always be located to one concrete task.
func (t *taskExecer) locatableError(component string, err error) error {
	if err == nil {
		return nil
	}
	return errors.Wrapf(err, "datax task[jobID=%d,taskGroupID=%d,taskID=%d,key=%s] %s failed",
		t.JobID(), t.TaskGroupID(), t.taskID, t.key, component)
}

// JobID - Job identifier parsed from the key (set by the container via config coordinates).
func (t *taskExecer) JobID() int64 {
	return t.jobID
}

// TaskGroupID - Task group identifier.
func (t *taskExecer) TaskGroupID() int64 {
	return t.taskGroupID
}

// Do - The execution function for one attempt of the task. The container may
// invoke Do again after a retry decision; every attempt gets a fresh channel
// and exchanger lifecycle so partial records and shutdown flags from a failed
// attempt cannot leak into the next one.
func (t *taskExecer) Do() (err error) {
	attempt := t.attemptCount.Inc()
	log.Debugf("taskExecer %v start to do attempt %d", t.key, attempt)
	defer log.Debugf("taskExecer %v end to do attempt %d", t.key, attempt)
	return t.runAttempt()
}

// runAttempt starts the reader and writer runners, waits for both to finish and
// returns the single decisive error. The writer error has priority because it
// represents the final write/commit outcome; a clean upstream termination does
// not mask a failed write.
func (t *taskExecer) runAttempt() error {
	// A fresh transport path per attempt keeps channel counters and buffered
	// records consistent with the records actually processed by this attempt.
	ch := channel.NewChannel(t.ctx, t.taskConf)
	t.setChannel(ch)
	t.exchanger.Reset(ch)

	attemptCtx, cancel := context.WithCancel(t.ctx)
	t.attemptMu.Lock()
	t.attemptCancel = cancel
	t.attemptMu.Unlock()
	defer func() {
		t.attemptMu.Lock()
		t.attemptCancel = nil
		t.attemptMu.Unlock()
		cancel()
	}()

	results := make(chan runnerResult, 2)
	t.runnerWG.Add(2)
	go func() {
		defer t.runnerWG.Done()
		results <- runnerResult{component: "writer", err: t.writerRunner.Run(attemptCtx)}
	}()
	go func() {
		defer t.runnerWG.Done()
		results <- runnerResult{component: "reader", err: t.readerRunner.Run(attemptCtx)}
	}()

	var writerErr, readerErr error
	for i := 0; i < 2; i++ {
		r := <-results
		if r.err != nil {
			// Stop the other side as soon as one side fails; its context and
			// the exchanger shutdown signal make it exit without committing
			// further data.
			cancel()
		}
		switch r.component {
		case "writer":
			writerErr = r.err
		case "reader":
			readerErr = r.err
		}
	}
	// Reap the runner goroutines before returning so that Do never leaves a
	// writer goroutine behind after the scheduler considers the attempt done.
	t.runnerWG.Wait()

	if writerErr != nil {
		return t.locatableError("writer", writerErr)
	}
	if readerErr != nil {
		return t.locatableError("reader", readerErr)
	}
	return nil
}

func (t *taskExecer) setChannel(ch *channel.Channel) {
	t.chanMu.Lock()
	t.channel = ch
	t.chanMu.Unlock()
}

// WriterSupportsFailover - Indicates whether the writer supports failover or error retry mechanisms
func (t *taskExecer) WriterSuportFailOverport() bool {
	task, ok := t.writerRunner.Plugin().(writer.Task)
	if !ok {
		return false
	}
	return task.SupportFailOver()
}

// Shutdown - Stops the current attempt and closes the reader/writer exchange.
// It is idempotent and safe to call from the retry path and the cancellation
// path concurrently. It returns only after every reader/writer runner
// goroutine of the current attempt has exited.
func (t *taskExecer) Shutdown() {
	log.Debugf("taskExecer %v starts to shutdown", t.key)
	defer log.Debugf("taskExecer %v ends to shutdown", t.key)

	// 1. Cancel the attempt context. The parent container context cancellation
	// already propagates, but the retry path cancels the attempt explicitly.
	t.attemptMu.Lock()
	cancel := t.attemptCancel
	t.attemptMu.Unlock()
	if cancel != nil {
		cancel()
	}

	// 2. Unblock any receiver/sender parked on the exchange channel. This is
	// the coordinated channel drain/stop signal: blocked GetFromReader calls
	// return ErrShutdown instead of spinning or waiting forever.
	_ = t.exchanger.Shutdown()

	// 3. Give the runner plugins their own shutdown hooks (for custom
	// receivers/writers that hold external resources). These are idempotent.
	_ = t.readerRunner.Shutdown()
	_ = t.writerRunner.Shutdown()

	// 4. Wait for all runner goroutines to leave. With context cancellation
	// and the exchange stop above this is bounded by the runners' own
	// ctx-aware loops; no fixed long sleep is involved.
	t.runnerWG.Wait()
}

// Stats - Information or metrics related to the task's execution
type Stats struct {
	TaskID  int64             `json:"taskID"`
	Channel channel.StatsJSON `json:"channel"`
}

// Get Stats - Retrieves the statistical information related to the task's execution
func (t *taskExecer) Stats() Stats {
	t.chanMu.RLock()
	ch := t.channel
	t.chanMu.RUnlock()
	if ch == nil {
		return Stats{TaskID: t.taskID}
	}
	return Stats{
		TaskID:  t.taskID,
		Channel: ch.StatsJSON(),
	}
}
