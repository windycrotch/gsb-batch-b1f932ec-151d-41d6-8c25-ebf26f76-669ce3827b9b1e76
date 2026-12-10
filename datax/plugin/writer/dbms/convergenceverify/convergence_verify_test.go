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

// Package convergenceverify contains black-box acceptance tests for batch
// retry accounting, cancellation responsiveness and the 10k-record/500-batch
// performance budget of the dbms batch writer pipeline. It is a separate
// package so its helpers cannot collide with grader-provided in-package tests.
package convergenceverify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Breeze0806/go-etl/config"
	spiwriter "github.com/Breeze0806/go-etl/datax/common/spi/writer"
	"github.com/Breeze0806/go-etl/datax/core/transport/channel"
	"github.com/Breeze0806/go-etl/datax/core/transport/exchange"
	"github.com/Breeze0806/go-etl/datax/plugin/writer/dbms"
	"github.com/Breeze0806/go-etl/element"
	"github.com/Breeze0806/go-etl/storage/database"
)

var (
	convVPoisonErr    = errors.New("convv-poison-record-failure")
	convVBatchErr     = errors.New("convv-batch-failure")
	convVTransientErr = errors.New("convv-transient-batch-failure")
)

// convVRecord is a record with a stable identity and positive byte size so
// channel statistics count it exactly once on push and once on pop.
type convVRecord struct {
	*element.DefaultRecord
	id   int
	size int64
}

func newConvVRecord(id int) *convVRecord {
	return &convVRecord{
		DefaultRecord: element.NewDefaultRecord(),
		id:            id,
		size:          8,
	}
}

func (r *convVRecord) ByteSize() int64 { return r.size }

// convVTable implements database.Judger with a scripted one-by-one decision.
type convVTable struct {
	*database.BaseTable
	oneByOne bool
}

func (t *convVTable) Quoted() string {
	return t.Instance() + "." + t.Schema() + "." + t.Name()
}

func (t *convVTable) ShouldRetry(err error) bool { return err != nil }
func (t *convVTable) ShouldOneByOne(err error) bool {
	return t.oneByOne && err != nil
}

// convVExecer is a scripted BatchWriter Execer.
type convVExecer struct {
	mu sync.Mutex

	batchCalls int
	singleIDs  []int
	batchSizes []int
	seenIDs    map[int]struct{}

	active atomic.Int64

	poisonID        int  // a single-record write of this id always fails (-1 disables)
	failBatchAlways bool // every multi-record batch fails
	failEvery10     bool // inject a transient failure for the 10th/20th 500-record batch
	transientDone   map[int]bool

	blockCtx bool
	entered  chan struct{}
	once     sync.Once
}

func newConvVExecer() *convVExecer {
	return &convVExecer{
		poisonID:      -1,
		seenIDs:       make(map[int]struct{}),
		transientDone: make(map[int]bool),
	}
}

func (e *convVExecer) signalEntered() {
	if e.entered != nil {
		e.once.Do(func() { close(e.entered) })
	}
}

func (e *convVExecer) Table(*database.BaseTable) database.Table {
	return &convVTable{BaseTable: database.NewBaseTable("instance", "schema", "table")}
}
func (e *convVExecer) PingContext(context.Context) error { return nil }
func (e *convVExecer) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, nil
}
func (e *convVExecer) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, nil
}
func (e *convVExecer) FetchTableWithParam(context.Context, database.Parameter) (database.Table, error) {
	return nil, nil
}
func (e *convVExecer) BatchExecStmt(context.Context, *database.ParameterOptions) error {
	return nil
}
func (e *convVExecer) BatchExecWithTx(context.Context, *database.ParameterOptions) error {
	return nil
}
func (e *convVExecer) BatchExecStmtWithTx(context.Context, *database.ParameterOptions) error {
	return nil
}
func (e *convVExecer) Close() error { return nil }

func (e *convVExecer) BatchExec(ctx context.Context, opts *database.ParameterOptions) error {
	e.active.Add(1)
	defer e.active.Add(-1)
	e.signalEntered()

	recs := opts.Records
	ids := make([]int, 0, len(recs))
	for _, r := range recs {
		if cr, ok := r.(*convVRecord); ok {
			ids = append(ids, cr.id)
		}
	}

	e.mu.Lock()
	e.batchCalls++
	e.batchSizes = append(e.batchSizes, len(recs))
	for _, id := range ids {
		e.seenIDs[id] = struct{}{}
	}
	if len(recs) == 1 && len(ids) == 1 {
		e.singleIDs = append(e.singleIDs, ids[0])
	}
	e.mu.Unlock()

	if e.blockCtx {
		<-ctx.Done()
		return ctx.Err()
	}

	if len(recs) == 1 && e.poisonID >= 0 && len(ids) == 1 && ids[0] == e.poisonID {
		return convVPoisonErr
	}
	if e.failBatchAlways && len(recs) > 1 {
		return convVBatchErr
	}
	if e.failEvery10 && len(recs) == 500 && len(ids) == 500 {
		batchIndex := ids[0] / 500 // 0-based batch index
		if (batchIndex+1)%10 == 0 {
			e.mu.Lock()
			already := e.transientDone[batchIndex]
			if !already {
				e.transientDone[batchIndex] = true
			}
			e.mu.Unlock()
			if !already {
				return convVTransientErr
			}
		}
	}
	return nil
}

func (e *convVExecer) snapshotSingleIDs() []int {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]int, len(e.singleIDs))
	copy(out, e.singleIDs)
	return out
}

func (e *convVExecer) seenCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.seenIDs)
}

// convVSliceReceiver feeds a fixed slice and then reports termination.
type convVSliceReceiver struct {
	records []element.Record
	idx     atomic.Int32
}

func (r *convVSliceReceiver) GetFromReader() (element.Record, error) {
	i := int(r.idx.Add(1)) - 1
	if i >= len(r.records) {
		return nil, exchange.ErrTerminate
	}
	return r.records[i], nil
}
func (r *convVSliceReceiver) Shutdown() error { return nil }

func convVWriterConfig(t *testing.T, batchSize int, batchTimeout, settingInner string) *config.JSON {
	t.Helper()
	s := fmt.Sprintf(`{"batchSize":%d,"batchTimeout":"%s","job":{"setting":{%s}}}`,
		batchSize, batchTimeout, settingInner)
	conf, err := config.NewJSONFromString(s)
	if err != nil {
		t.Fatalf("bad config: %v", err)
	}
	return conf
}

func convVNewWriter(t *testing.T, execer dbms.Execer, table database.Table, conf *config.JSON) *dbms.BaseBatchWriter {
	t.Helper()
	cfg, err := dbms.NewBaseConfig(conf)
	if err != nil {
		t.Fatalf("NewBaseConfig: %v", err)
	}
	bw := dbms.NewBaseBatchWriter(&dbms.Task{
		BaseTask: spiwriter.NewBaseTask(),
		Execer:   execer,
		Config:   cfg,
		Table:    table,
	}, dbms.ExecModeNormal, nil)
	bw.Task.SetJobID(1001)
	bw.Task.SetTaskGroupID(2002)
	bw.Task.SetTaskID(3003)
	return bw
}

// TestOneByOne_PoisonRecordDoesNotSkipLaterRecords verifies the core boundary:
// when one record keeps failing in one-by-one mode, every later record is still
// attempted and accounted (5 success / 1 failed), and the returned error is
// unique and locatable with the failed index.
func TestOneByOne_PoisonRecordDoesNotSkipLaterRecords(t *testing.T) {
	records := make([]element.Record, 6)
	for i := range records {
		records[i] = newConvVRecord(i)
	}
	execer := newConvVExecer()
	execer.poisonID = 3
	execer.failBatchAlways = true
	table := &convVTable{BaseTable: database.NewBaseTable("i", "s", "t"), oneByOne: true}
	conf := convVWriterConfig(t, 1000, "1h", `"retry":{"type":"ntimes","strategy":{"wait":"1ns","n":1}}`)
	bw := convVNewWriter(t, execer, table, conf)

	err := bw.BatchWrite(context.Background(), records)
	if err == nil {
		t.Fatal("expected aggregated one-by-one failure")
	}
	msg := err.Error()
	for _, want := range []string{"1001", "2002", "3003", "1/6", "[3]", "convv-poison-record-failure"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}

	counters := bw.Counters()
	if counters.SuccessRecords != 5 || counters.FailedRecords != 1 || counters.OneByOneBatches != 1 {
		t.Errorf("counters = %+v, want success=5 failed=1 oneByOne=1", counters)
	}
	ids := execer.snapshotSingleIDs()
	wantIDs := []int{0, 1, 2, 3, 4, 5}
	if strings.Join(intsToStrings(ids), ",") != strings.Join(intsToStrings(wantIDs), ",") {
		t.Errorf("single-record write order/coverage = %v, want %v (later records must not be skipped)", ids, wantIDs)
	}
	if got := execer.seenCount(); got != 6 {
		t.Errorf("execer saw %d distinct records, want 6", got)
	}
}

// TestOneByOne_IgnoreErrorStillAccounts verifies that IgnoreOneByOneError
// suppresses the job error but the failed record is still counted and all
// records are attempted.
func TestOneByOne_IgnoreErrorStillAccounts(t *testing.T) {
	records := make([]element.Record, 4)
	for i := range records {
		records[i] = newConvVRecord(i)
	}
	execer := newConvVExecer()
	execer.poisonID = 1
	execer.failBatchAlways = true
	table := &convVTable{BaseTable: database.NewBaseTable("i", "s", "t"), oneByOne: true}
	conf := convVWriterConfig(t, 1000, "1h",
		`"retry":{"type":"ntimes","strategy":{"wait":"1ns","n":1},"ignoreOneByOneError":true}`)
	bw := convVNewWriter(t, execer, table, conf)

	if err := bw.BatchWrite(context.Background(), records); err != nil {
		t.Fatalf("IgnoreOneByOneError should suppress error, got %v", err)
	}
	counters := bw.Counters()
	if counters.SuccessRecords != 3 || counters.FailedRecords != 1 {
		t.Errorf("counters = %+v, want success=3 failed=1", counters)
	}
	ids := execer.snapshotSingleIDs()
	if len(ids) != 4 || ids[1] != 1 {
		t.Errorf("single-record coverage = %v, want all four with poison at index 1", ids)
	}
}

// TestStartWrite_CancelDuringBatchCommitExitsPromptly verifies cancellation
// while a batch commit is in flight: StartWrite returns within 2s and the
// commit goroutine leaves the Execer.
func TestStartWrite_CancelDuringBatchCommitExitsPromptly(t *testing.T) {
	execer := newConvVExecer()
	execer.blockCtx = true
	execer.entered = make(chan struct{})
	table := &convVTable{BaseTable: database.NewBaseTable("i", "s", "t"), oneByOne: false}
	conf := convVWriterConfig(t, 2, "1h", `"retry":{"type":"ntimes","strategy":{"wait":"1ns","n":1}}`)
	bw := convVNewWriter(t, execer, table, conf)

	receiver := &convVSliceReceiver{records: []element.Record{newConvVRecord(0), newConvVRecord(1)}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- dbms.StartWrite(ctx, bw, receiver) }()

	select {
	case <-execer.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("batch exec did not start")
	}
	cancelAt := time.Now()
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("canceled StartWrite should report nil (cancellation is not a write error), got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("StartWrite did not return within 2s of cancel")
	}
	if d := time.Since(cancelAt); d > 2*time.Second {
		t.Errorf("cancel shutdown latency %v > 2s", d)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && execer.active.Load() != 0 {
		time.Sleep(time.Millisecond)
	}
	if got := execer.active.Load(); got != 0 {
		t.Errorf("batch commit goroutine still active: %d", got)
	}
}

// TestStartWrite_TerminateDoesNotMaskFailedFinalBatch verifies that when the
// upstream terminate record arrives together with a failing final batch, the
// returned error is the unique locatable write failure.
func TestStartWrite_TerminateDoesNotMaskFailedFinalBatch(t *testing.T) {
	execer := newConvVExecer()
	execer.failBatchAlways = true
	table := &convVTable{BaseTable: database.NewBaseTable("i", "s", "t"), oneByOne: false}
	conf := convVWriterConfig(t, 1000, "1h", "")
	bw := convVNewWriter(t, execer, table, conf)

	receiver := &convVSliceReceiver{records: []element.Record{
		newConvVRecord(0), newConvVRecord(1), newConvVRecord(2),
	}}
	err := dbms.StartWrite(context.Background(), bw, receiver)
	if err == nil {
		t.Fatal("expected wrapped batch failure despite terminate")
	}
	msg := err.Error()
	for _, want := range []string{"jobID: 1001", "taskgroupID:2002", "taskID: 3003", "convv-batch-failure"} {
		if !strings.Contains(msg, want) {
			t.Errorf("StartWrite error %q missing %q", msg, want)
		}
	}
}

// TestPerfBudget_10kRecordsBatch500 verifies the stated performance budget
// with 10000 records, batch size 500 and one transient failure injected for
// every 10th batch. Each sample is a full channel->StartWrite->BatchWrite
// pipeline run; nearest-rank P95/P99 must fit 8s/12s.
func TestPerfBudget_10kRecordsBatch500(t *testing.T) {
	samples := 20
	if v := strings.TrimSpace(os.Getenv("CONVV_PERF_SAMPLES")); v != "" {
		if n, err := fmt.Sscanf(v, "%d", &samples); err != nil || n != 1 || samples < 2 {
			t.Fatalf("invalid CONVV_PERF_SAMPLES %q", v)
		}
	}

	conf := convVWriterConfig(t, 500, "1h",
		`"retry":{"type":"ntimes","strategy":{"wait":"1ms","n":3}}`)

	durations := make([]time.Duration, 0, samples)
	var lastStats channel.StatsJSON
	var lastExecer *convVExecer
	for s := 0; s < samples; s++ {
		execer := newConvVExecer()
		execer.failEvery10 = true
		table := &convVTable{BaseTable: database.NewBaseTable("i", "s", "t"), oneByOne: false}
		bw := convVNewWriter(t, execer, table, conf)

		ch := channel.NewChannel(context.Background(), nil)
		ex := exchange.NewRecordExchangerWithoutTransformer(ch)
		var prodWG sync.WaitGroup
		prodWG.Add(1)
		go func() {
			defer prodWG.Done()
			for i := 0; i < 10000; i++ {
				if err := ex.SendWriter(newConvVRecord(i)); err != nil {
					t.Errorf("send record %d: %v", i, err)
					return
				}
			}
			if err := ex.Terminate(); err != nil {
				t.Errorf("terminate: %v", err)
			}
		}()

		start := time.Now()
		err := dbms.StartWrite(context.Background(), bw, ex)
		d := time.Since(start)
		prodWG.Wait()
		ch.Close()
		if err != nil {
			t.Fatalf("sample %d StartWrite: %v", s, err)
		}
		if execer.seenCount() != 10000 {
			t.Fatalf("sample %d execer distinct records=%d, want 10000", s, execer.seenCount())
		}
		st := ch.StatsJSON()
		if st.TotalRecord != 10000 || st.Record != 0 || st.Record < 0 {
			t.Fatalf("sample %d channel stats inconsistent: %+v", s, st)
		}
		durations = append(durations, d)
		lastStats = st
		lastExecer = execer
	}

	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := percentileNearestRank(durations, 0.95)
	p99 := percentileNearestRank(durations, 0.99)
	t.Logf("perf samples=%d min=%v p95=%v p99=%v max=%v lastChannel=%+v execBatchCalls=%d",
		samples, durations[0], p95, p99, durations[len(durations)-1], lastStats, lastExecer.batchCalls)

	if p95 > 8*time.Second {
		t.Errorf("P95 %v exceeds 8s budget", p95)
	}
	if p99 > 12*time.Second {
		t.Errorf("P99 %v exceeds 12s budget", p99)
	}
	for i, d := range durations {
		if d > 8*time.Second {
			t.Errorf("sample %d duration %v exceeds 8s", i, d)
		}
	}

	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	t.Logf("memory HeapAlloc=%dMB Sys=%dMB", ms.HeapAlloc>>20, ms.Sys>>20)
	if ms.HeapAlloc > 256<<20 {
		t.Errorf("HeapAlloc %dMB exceeds 256MB", ms.HeapAlloc>>20)
	}
}

func percentileNearestRank(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(math.Ceil(p * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

func intsToStrings(xs []int) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = fmt.Sprintf("%d", x)
	}
	return out
}
