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

package dbms

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Breeze0806/go-etl/datax/common/plugin"
	"github.com/Breeze0806/go-etl/datax/core/transport/exchange"
	"github.com/Breeze0806/go-etl/element"
	"github.com/Breeze0806/go-etl/schedule"
	"github.com/Breeze0806/go-etl/storage/database"
	"github.com/pingcap/errors"
)

// Execution Mode
const (
	ExecModeNormal = "Normal" // Non-Transactional Execution
	ExecModeStmt   = "Stmt"   // prepare/exec without Transaction
	ExecModeTx     = "Tx"     // Transactional Execution
	ExecModeStmtTx = "StmtTx" // prepare/exec with Transaction
)

// BatchWriter - A tool or component used for writing data in batches.
type BatchWriter interface {
	JobID() int64                                                   // Job ID - A unique identifier for a job or task.
	TaskGroupID() int64                                             // Task Group ID - A unique identifier for a group of tasks.
	TaskID() int64                                                  // Task ID - A unique identifier for a specific task within a task group.
	BatchSize() int                                                 // Batch Size - The number of records to be written in a single batch.
	BatchTimeout() time.Duration                                    // Batch Timeout - The maximum time allowed for a single batch write operation.
	BatchWrite(ctx context.Context, records []element.Record) error // Batch Write - The process of writing data in batches.
}

// BaseBatchWriter - A basic implementation of a batch writer, providing the fundamental functionality for writing data in batches.
type BaseBatchWriter struct {
	Task     *Task
	execMode string
	strategy schedule.RetryStrategy
	judger   database.Judger
	opts     *database.ParameterOptions
	counters recordCounters
}

// recordCounters holds atomic per-record accounting for one-by-one retries.
type recordCounters struct {
	SuccessRecords  atomic.Int64
	FailedRecords   atomic.Int64
	OneByOneBatches atomic.Int64
}

// NewBaseBatchWriter - Creates a new instance of the basic batch writer based on the task, execution mode, and transaction options.
func NewBaseBatchWriter(task *Task, execMode string, opts *sql.TxOptions) *BaseBatchWriter {
	w := &BaseBatchWriter{
		Task:     task,
		execMode: execMode,
	}

	if j, ok := task.Table.(database.Judger); ok {
		strategy, err := task.Config.GetRetryStrategy(j)
		if err != nil {
			log.Warnf("jobID: %v taskgroupID:%v taskID: %v GetRetryStrategy fail error: %v",
				task.JobID(), task.TaskGroupID(), task.TaskID(), err)
		}
		w.strategy = strategy
		w.judger = j
	}

	if w.strategy == nil {
		w.strategy = schedule.NewNoneRetryStrategy()
	}

	w.opts = &database.ParameterOptions{
		Table:     task.Table,
		Mode:      task.Config.GetWriteMode(),
		TxOptions: opts,
	}
	return w
}

// JobID - The unique identifier for a job.
func (b *BaseBatchWriter) JobID() int64 {
	return b.Task.JobID()
}

// TaskGroupID - The unique identifier for a group of tasks.
func (b *BaseBatchWriter) TaskGroupID() int64 {
	return b.Task.TaskGroupID()
}

// TaskID - The unique identifier for a specific task within a task group.
func (b *BaseBatchWriter) TaskID() int64 {
	return b.Task.TaskID()
}

// BatchSize - The number of records to be inserted in a single batch.
func (b *BaseBatchWriter) BatchSize() int {
	return b.Task.Config.GetBatchSize()
}

// BatchTimeout - The maximum time allowed for a single batch insertion.
func (b *BaseBatchWriter) BatchTimeout() time.Duration {
	return b.Task.Config.GetBatchTimeout()
}

// RecordCounters holds the observable per-record write accounting for a
// BatchWriter. The counters are updated only for the final outcome of each
// record in one-by-one retry mode, so success + failure equals the number of
// records that entered the one-by-one path.
type RecordCounters struct {
	SuccessRecords  int64
	FailedRecords   int64
	OneByOneBatches int64
}

// BatchWrite - The process of writing data in batches.
func (b *BaseBatchWriter) BatchWrite(ctx context.Context, records []element.Record) (err error) {
	retry := schedule.NewRetryTask(ctx, b.strategy, newWriteTask(func() error {
		return b.batchWriteWithLog(ctx, records, "")
	}))
	err = retry.Do()

	if b.judger != nil && b.judger.ShouldOneByOne(err) {
		return b.writeOneByOne(ctx, records, err)
	}
	return err
}

// writeOneByOne retries every record individually after a batch-level failure
// that the judger classifies as suitable for one-by-one isolation. Every record
// is attempted exactly through the retry strategy: a persistently failing
// record is counted as failed and does NOT cause the remaining records to be
// skipped. When IgnoreOneByOneError is set, failures are still counted and
// logged but the batch is accepted; otherwise a single locatable aggregate
// error is returned after all records have been processed.
func (b *BaseBatchWriter) writeOneByOne(ctx context.Context, records []element.Record, batchErr error) error {
	var firstErr error
	var failedCount int64
	var succeededCount int64
	failedIndexes := make([]int, 0)

	for i := range records {
		// Respect cancellation between records so a canceled job stops
		// launching new write attempts promptly.
		if err := ctx.Err(); err != nil {
			return err
		}

		record := records[i]
		retry := schedule.NewRetryTask(ctx, b.strategy, newWriteTask(func() error {
			return b.batchWriteWithLog(ctx, []element.Record{record}, "one by one")
		}))
		writeErr := retry.Do()
		if writeErr != nil {
			failedCount++
			failedIndexes = append(failedIndexes, i)
			b.counters.FailedRecords.Add(1)
			if firstErr == nil {
				firstErr = writeErr
			}
			log.Errorf("jobID: %v taskgroupID:%v taskID: %v one-by-one record index %v/%v failed after retries: %+v",
				b.JobID(), b.TaskGroupID(), b.TaskID(), i, len(records), writeErr)
			// Continue with the following records instead of returning early:
			// skipping them would both undercount failures and leave data
			// unaccounted for.
			continue
		}
		succeededCount++
		b.counters.SuccessRecords.Add(1)
	}
	b.counters.OneByOneBatches.Add(1)

	log.Infof("jobID: %v taskgroupID:%v taskID: %v one-by-one write finished: total=%v success=%v failed=%v failedIndexes=%v batchErr=%v",
		b.JobID(), b.TaskGroupID(), b.TaskID(), len(records), succeededCount, failedCount, failedIndexes, batchErr)

	if failedCount > 0 && !b.Task.Config.IgnoreOneByOneError() {
		return errors.Wrapf(firstErr,
			"jobID: %v taskgroupID:%v taskID: %v one-by-one write failed: %d/%d records failed at indexes %v",
			b.JobID(), b.TaskGroupID(), b.TaskID(), failedCount, len(records), failedIndexes)
	}
	return nil
}

// Counters returns a snapshot of the per-record write counters.
func (b *BaseBatchWriter) Counters() RecordCounters {
	return RecordCounters{
		SuccessRecords:  b.counters.SuccessRecords.Load(),
		FailedRecords:   b.counters.FailedRecords.Load(),
		OneByOneBatches: b.counters.OneByOneBatches.Load(),
	}
}

func (b *BaseBatchWriter) batchWrite(ctx context.Context, records []element.Record) error {
	b.opts.Records = records
	defer func() {
		b.opts.Records = nil
	}()
	switch b.execMode {
	case ExecModeTx:
		return b.Task.Execer.BatchExecWithTx(ctx, b.opts)
	case ExecModeStmt:
		return b.Task.Execer.BatchExecStmt(ctx, b.opts)
	case ExecModeStmtTx:
		return b.Task.Execer.BatchExecStmtWithTx(ctx, b.opts)
	}
	return b.Task.Execer.BatchExec(ctx, b.opts)
}

func (b *BaseBatchWriter) batchWriteWithLog(ctx context.Context, records []element.Record, msg string) (err error) {
	if err = b.batchWrite(ctx, records); err != nil {
		log.Debugf("jobID: %v taskgroupID:%v taskID: %v batchWrite(%v) %v error: %+v",
			b.JobID(), b.TaskGroupID(), b.TaskID(), records, msg, err)
	}
	return
}

type writeTask struct {
	do func() error
}

func newWriteTask(do func() error) *writeTask {
	return &writeTask{
		do: do,
	}
}

func (t *writeTask) Do() error {
	return t.do()
}

// StartWrite - Begins the process of writing records to the database using the batch writer and record receiver.
func StartWrite(ctx context.Context, w BatchWriter,
	receiver plugin.RecordReceiver) (err error) {
	recordChan := make(chan element.Record)
	// getterCtx is canceled when the write loop ends or the outer ctx is
	// canceled, which unblocks the record-fetch goroutine.
	getterCtx, stopGetter := context.WithCancel(ctx)
	var getterWG sync.WaitGroup

	var getErrMu sync.Mutex
	var getErr error
	setGetErr := func(e error) {
		getErrMu.Lock()
		getErr = e
		getErrMu.Unlock()
	}
	readGetErr := func() error {
		getErrMu.Lock()
		defer getErrMu.Unlock()
		return getErr
	}

	getterWG.Add(1)
	// Reads records from the record receiver and places them into the recordChan channel.
	go func() {
		defer func() {
			getterWG.Done()
			// Closes the recordChan channel.
			close(recordChan)
			log.Debugf("jobID: %v taskgroupID:%v taskID: %v get records end",
				w.JobID(), w.TaskGroupID(), w.TaskID())
		}()
		log.Debugf("jobID: %v taskgroupID:%v taskID: %v start to get records",
			w.JobID(), w.TaskGroupID(), w.TaskID())
		for {
			select {
			case <-getterCtx.Done():
				return
			default:
			}
			record, rerr := receiver.GetFromReader()
			if rerr != nil && rerr != exchange.ErrEmpty {
				// Terminal receiver error (terminate, shutdown or a real read
				// failure); publish it for the main loop.
				setGetErr(rerr)
				return
			}
			// When the record receiver returns a non-empty error, it is written to the recordChan.
			if rerr != exchange.ErrEmpty {
				select {
				// Prevents records from not being written to the recordChan when the context (ctx) is closed.
				case <-getterCtx.Done():
					return
				case recordChan <- record:
				}
			}
		}
	}()

	ticker := time.NewTicker(w.BatchTimeout())
	defer ticker.Stop()
	var records []element.Record
	flush := func() error {
		if len(records) == 0 {
			return nil
		}
		flushErr := w.BatchWrite(ctx, records)
		if flushErr != nil {
			log.Errorf("jobID: %v taskgroupID:%v taskID: %v BatchWrite(%v) error: %+v",
				w.JobID(), w.TaskGroupID(), w.TaskID(), records, flushErr)
		}
		records = nil
		return flushErr
	}

	log.Debugf("jobID: %v taskgroupID:%v taskID: %v start to BatchWrite",
		w.JobID(), w.TaskGroupID(), w.TaskID())
	for {
		select {
		// External cancellation stops the write loop promptly. The fetch
		// goroutine is unblocked via getterCtx and waited on before returning,
		// so no writer-side goroutine keeps submitting data.
		case <-ctx.Done():
			stopGetter()
			getterWG.Wait()
			// Starting a write is not considered an error when externally canceled.
			return nil
		case record, ok := <-recordChan:
			if !ok {
				// Writes the remaining records to the database when the writing process ends.
				if flushErr := flush(); flushErr != nil {
					err = flushErr
				} else if ge := readGetErr(); ge != nil {
					err = ge
				}
				goto End
			}
			records = append(records, record)

			// Writes records to the database when the number of records exceeds the single batch size.
			if len(records) >= w.BatchSize() {
				if flushErr := flush(); flushErr != nil {
					err = flushErr
					goto End
				}
			}
		// Writes records to the database when the timeout is reached even if the number of records does not reach the single batch size.
		case <-ticker.C:
			if flushErr := flush(); flushErr != nil {
				err = flushErr
				goto End
			}
		}
	}
End:
	stopGetter()
	log.Debugf("jobID: %v taskgroupID:%v taskID: %v wait all goroutine",
		w.JobID(), w.TaskGroupID(), w.TaskID())
	// Waits for the fetch goroutine to finish.
	getterWG.Wait()
	log.Debugf("jobID: %v taskgroupID:%v taskID: %v wait all goroutine end",
		w.JobID(), w.TaskGroupID(), w.TaskID())
	switch {
	// Starting a write is not considered an error when externally canceled.
	case ctx.Err() != nil:
		return nil
	// Stopping due to an upstream termination signal is also not an error.
	case err == exchange.ErrTerminate:
		return nil
	}
	if err == nil {
		return nil
	}
	return errors.Wrapf(err, "jobID: %v taskgroupID:%v taskID: %v", w.JobID(), w.TaskGroupID(), w.TaskID())
}
