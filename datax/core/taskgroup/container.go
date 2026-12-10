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
	"strings"
	"sync"
	"time"

	"github.com/Breeze0806/go-etl/config"
	coreconst "github.com/Breeze0806/go-etl/datax/common/config/core"
	"github.com/Breeze0806/go-etl/datax/core"
	"github.com/Breeze0806/go-etl/datax/core/statistics/container"
	"github.com/Breeze0806/go-etl/element"
	"github.com/Breeze0806/go-etl/schedule"
	"github.com/pingcap/errors"
)

// Container represents the environment for a group of tasks.
type Container struct {
	*core.BaseCotainer

	Err error

	jobID          int64
	taskGroupID    int64
	scheduler      *schedule.TaskSchduler
	wg             sync.WaitGroup
	tasks          *taskManager
	ctx            context.Context
	reportInterval time.Duration
	retryInterval  time.Duration
	sleepInterval  time.Duration
	retryMaxCount  int32
}

// NewContainer creates a task group container based on the JSON configuration conf.
// If jobID or taskGroupID is invalid, an error will be reported.
func NewContainer(ctx context.Context, conf *config.JSON) (c *Container, err error) {
	c = &Container{
		BaseCotainer: core.NewBaseCotainer(),
		tasks:        newTaskManager(),
		ctx:          ctx,
	}
	c.SetConfig(conf)
	c.SetMetrics(container.NewMetrics())
	c.jobID, err = c.Config().GetInt64(coreconst.DataxCoreContainerJobID)
	if err != nil {
		return nil, err
	}
	c.taskGroupID, err = c.Config().GetInt64(coreconst.DataxCoreContainerTaskGroupID)
	if err != nil {
		return nil, err
	}
	c.Metrics().Set("taskGroupID", c.taskGroupID)
	c.reportInterval = time.Duration(
		c.Config().GetInt64OrDefaullt(coreconst.DataxCoreContainerTaskGroupReportinterval, 1)) * time.Second
	c.sleepInterval = time.Duration(
		c.Config().GetInt64OrDefaullt(coreconst.DataxCoreContainerTaskGroupSleepinterval, 1)) * time.Second
	c.retryInterval = time.Duration(
		c.Config().GetInt64OrDefaullt(coreconst.DataxCoreContainerTaskFailoverRetryintervalinmsec, 1000)) * time.Millisecond
	c.retryMaxCount = int32(c.Config().GetInt64OrDefaullt(coreconst.DataxCoreContainerTaskFailoverMaxretrytimes, 1))
	log.Infof("datax job(%v) taskgruop(%v) reportInterval: %v retryInterval: %v retryMaxCount: %v config: %v",
		c.jobID, c.taskGroupID, c.reportInterval, c.retryInterval, c.retryMaxCount, conf)
	return
}

// JobID refers to the unique identifier for a job.
func (c *Container) JobID() int64 {
	return c.jobID
}

// TaskGroupID refers to the unique identifier for a group of tasks.
func (c *Container) TaskGroupID() int64 {
	return c.taskGroupID
}

// Do represents the execution action.
func (c *Container) Do() error {
	return c.Start()
}

// Start initiates the execution of tasks using the task scheduler based on the JSON configurations.
func (c *Container) Start() (err error) {
	log.Infof("datax job(%v) taskgruop(%v)  start", c.jobID, c.taskGroupID)
	defer log.Infof("datax job(%v) taskgruop(%v)  end", c.jobID, c.taskGroupID)
	var taskConfigs []*config.JSON
	if taskConfigs, err = c.Config().GetConfigArray(coreconst.DataxJobContent); err != nil {
		return err
	}
	c.scheduler = schedule.NewTaskSchduler(
		int(c.Config().GetInt64OrDefaullt(coreconst.DataxCoreContainerTaskGroupMaxWorkerNumber, 4)), len(taskConfigs))
	defer c.scheduler.Stop()
	log.Infof("datax job(%v) taskgruop(%v) manager config", c.jobID, c.taskGroupID)
	for i := range taskConfigs {
		var taskExecer *taskExecer

		taskExecer, err = newTaskExecer(c.ctx, taskConfigs[i], c.jobID, c.taskGroupID, 0)
		if err != nil {
			return err
		}
		// Add the task executor to the pending execution queue.
		c.tasks.pushRemain(taskExecer)
	}
	log.Infof("datax job(%v) taskgruop(%v) start tasks", c.jobID, c.taskGroupID)
	var tasks []*taskExecer
	for i := 0; i < len(taskConfigs); i++ {
		// Move tasks from the pending execution queue to the running queue.
		te, ok := c.tasks.popRemainAndAddRun()
		if !ok {
			continue
		}
		tasks = append(tasks, te)
		// Begin the execution of tasks.
		if err = c.startTaskExecer(te); err != nil {
			return
		}
	}
	log.Infof("datax job(%v) taskgruop(%v) manage tasks", c.jobID, c.taskGroupID)
	// The pending-queue dispatch is paced by the configurable sleepInterval
	// ticker (the same cadence as the original scheduler loop). Cancellation
	// is always selected immediately, so shutdown never waits for a tick; the
	// retry backoff itself uses the cancellable retryInterval timer below.
	ticker := time.NewTicker(c.sleepInterval)
	defer ticker.Stop()
QueueLoop:
	// The task queue is not empty while running/pending tasks remain.
	for !c.tasks.isRunsEmpty() {
		for !c.tasks.isEmpty() {
			select {
			case <-c.ctx.Done():
				break QueueLoop
			default:
			}
			// Move tasks from the pending execution queue to the running queue.
			te, ok := c.tasks.popRemainAndAddRun()
			if !ok {
				select {
				case <-ticker.C:
				case <-c.ctx.Done():
					break QueueLoop
				}
				continue
			}
			if err = c.startTaskExecer(te); err != nil {
				return
			}
		}
		select {
		case <-c.ctx.Done():
			break QueueLoop
		case <-ticker.C:
		}
	}
	log.Infof("datax job(%v) taskgruop(%v) wait tasks end", c.jobID, c.taskGroupID)
	// Wait for all per-task watcher goroutines to settle.
	c.wg.Wait()
	// Stop the scheduler workers as a backstop: each worker is blocked inside
	// te.Do, which now waits for both reader/writer goroutines and returns
	// promptly after cancellation. Stop is idempotent (also deferred below).
	c.scheduler.Stop()

	// External cancellation is a definite ending reason. Every active watcher
	// has invoked te.Shutdown and the scheduler has reaped all Do calls, so no
	// writer goroutine remains committed to the target store. Report the
	// single canonical cancellation error.
	if c.ctx.Err() != nil {
		return c.ctx.Err()
	}

	return c.aggregateTaskErrors(tasks)
}

// aggregateTaskErrors builds the single deterministic job error from the
// tasks' terminal outcomes. Messages are de-duplicated and ordered by task
// identity so that concurrent termination/retry signals never produce two
// competing or ambiguous final errors.
func (c *Container) aggregateTaskErrors(tasks []*taskExecer) error {
	b := &strings.Builder{}
	seen := make(map[string]struct{})
	for _, t := range tasks {
		if t.Err == nil {
			continue
		}
		msg := t.Err.Error()
		if _, ok := seen[msg]; ok {
			continue
		}
		seen[msg] = struct{}{}
		if b.Len() != 0 {
			b.WriteString("; ")
		}
		b.WriteString(msg)
	}
	if b.Len() != 0 {
		return errors.NewNoStackError(b.String())
	}
	return nil
}

// waitRetryBackoff waits for the configured retry interval or until ctx is
// canceled. It uses a timer rather than a fixed sleep so cancellation is
// honored immediately and no long sleep can delay shutdown.
func waitRetryBackoff(ctx context.Context, interval time.Duration) bool {
	if interval <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// startTaskExecer initiates a task.
func (c *Container) startTaskExecer(te *taskExecer) (err error) {
	log.Debugf("datax job(%v) taskgruop(%v) task(%v) push", c.jobID, c.taskGroupID, te.Key())
	c.wg.Add(1)
	var errChan <-chan error
	// Add the task to the scheduler.
	errChan, err = c.scheduler.Push(te)
	if err != nil {
		// Remove a task from the running queue when an error occurs.
		c.tasks.removeRun(te)
		c.wg.Done()
		return err
	}
	go func(te *taskExecer) {
		log.Debugf("datax job(%v) taskgruop(%v) task(%v) start", c.jobID, c.taskGroupID, te.Key())
		defer func() {
			log.Debugf("datax job(%v) taskgruop(%v) task(%v) end", c.jobID, c.taskGroupID, te.Key())
			c.wg.Done()
		}()
		statsTimer := time.NewTicker(c.reportInterval)
		defer statsTimer.Stop()

		// handleResult applies the single retry/settlement decision for one
		// attempt result.
		handleResult := func(result error) {
			// Retry only when the attempt failed, the writer supports
			// failover, the retry budget remains and the container was not
			// canceled while the attempt was running.
			if result != nil && c.ctx.Err() == nil &&
				te.WriterSuportFailOverport() && te.AttemptCount() <= c.retryMaxCount {
				log.Debugf("datax job(%v) taskgruop(%v) task(%v) shutdown and retry. attemptCount: %v err: %v",
					c.jobID, c.taskGroupID, te.Key(), te.AttemptCount(), result)
				// Stop the failed attempt's runners and release its channel.
				te.Shutdown()
				// Cancellable backoff: a cancellation arriving during the wait
				// aborts the retry instead of discarding the outcome silently.
				if !waitRetryBackoff(c.ctx, c.retryInterval) {
					te.markInterrupted()
					c.tasks.removeRun(te)
					c.setStats(te)
					return
				}
				// Move a task from the running queue back to the pending queue.
				c.tasks.removeRunAndPushRemain(te)
				return
			}

			// Definitive settlement: retry budget exhausted, the writer does
			// not support failover, the result is clean, or cancellation raced
			// with the result. Record exactly one terminal, locatable outcome.
			c.tasks.removeRun(te)
			te.settle(result)
			c.setStats(te)
		}

		for {
			select {
			case result := <-errChan:
				handleResult(result)
				return
			case <-c.ctx.Done():
				// External cancellation or upstream shutdown propagated to the
				// container context: actively stop the task instead of leaving
				// its writer goroutines to commit data.
				//
				// If the attempt result is already buffered, settle it once so
				// a retry-exhausted failure concurrent with cancellation keeps
				// its unique locatable error instead of being dropped.
				select {
				case result := <-errChan:
					handleResult(result)
					return
				default:
				}
				te.Shutdown()
				te.markInterrupted()
				c.tasks.removeRun(te)
				c.setStats(te)
				return
			case <-statsTimer.C:
				c.setStats(te)
			}
		}
	}(te)
	return nil
}

func (c *Container) setStats(te *taskExecer) {
	key := "metrics." + element.FormatInt64(te.taskID)
	stats := te.Stats()

	c.Metrics().Set(key, stats)
}
