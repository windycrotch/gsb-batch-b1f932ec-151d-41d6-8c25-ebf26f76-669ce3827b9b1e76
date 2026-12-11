package a2a

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// recordingSink captures downstream event deliveries so tests can assert
// at-most-once delivery and no re-echo after terminal state.
type recordingSink struct {
	mu    sync.Mutex
	calls []sinkCall
}

type sinkCall struct {
	kind     string
	taskID   TaskID
	revision int64
}

func (s *recordingSink) deliver(_ context.Context, row TaskRow, kind string, payload TaskEventPayload) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, sinkCall{kind: kind, taskID: row.TaskID, revision: payload.Revision})
	return nil
}

func (s *recordingSink) countFor(taskID TaskID, kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.calls {
		if c.taskID == taskID && c.kind == kind {
			n++
		}
	}
	return n
}

func (s *recordingSink) waitForCount(t *testing.T, taskID TaskID, kind string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.countFor(taskID, kind) >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("sink deliveries for %s/%s = %d, want >= %d", taskID, kind, s.countFor(taskID, kind), want)
}

// publishManualEvent delivers a raw event envelope with a unique Nats-Msg-Id,
// simulating a broker redelivery of an already-seen event.
func publishManualEvent(t *testing.T, p *integrationPair, natsMsgID string, messageID MessageID, taskID TaskID, revision int64, kind string, payload TaskEventPayload) {
	t.Helper()
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	env := newEnvelope("adam-n200", "eve-local", EnvelopeTypeEvent, messageID, taskID, revision, rawPayload)
	envRaw, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	if _, err := p.bobNode.Publish(context.Background(), EventSubject("adam-n200", "eve-local", string(taskID), kind), envRaw, natsMsgID); err != nil {
		t.Fatalf("manual event publish %s: %v", natsMsgID, err)
	}
}

// Scenario: the same message is delivered repeatedly and concurrently; the
// downstream sink must observe each task/revision/kind at most once, and the
// normal single-task chain (accepted -> result, terminal completed) is
// unchanged.
func TestA2AIntegrationDuplicateEventDeliveryProcessedOnce(t *testing.T) {
	sink := &recordingSink{}
	p := newIntegrationPairWithSink(t, 0, sink.deliver)
	req := integrationRequest("msg_dupe_event")
	if _, err := p.alice.SendTask(context.Background(), req); err != nil {
		t.Fatalf("SendTask: %v", err)
	}
	accepted := waitForOutboundAccepted(t, p.aliceDB, req.MessageID)

	// In-flight duplicate: a status event for the already-seen revision is
	// delivered downstream once; concurrent redeliveries are dropped.
	statusPayload := TaskEventPayload{TaskID: accepted.TaskID, State: TaskStateWorking, Revision: accepted.Revision, Content: "still working"}
	publishManualEvent(t, p, "manual-status-0", "msg_dupe_event_status", accepted.TaskID, accepted.Revision, EventKindStatus, statusPayload)
	sink.waitForCount(t, accepted.TaskID, EventKindStatus, 1)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			publishManualEvent(t, p, fmt.Sprintf("manual-status-dupe-%d", i), MessageID(fmt.Sprintf("msg_dupe_event_status_%d", i)), accepted.TaskID, accepted.Revision, EventKindStatus, statusPayload)
		}(i)
	}
	wg.Wait()
	time.Sleep(400 * time.Millisecond)
	if got := sink.countFor(accepted.TaskID, EventKindStatus); got != 1 {
		t.Fatalf("status delivered downstream %d times under concurrent redelivery, want 1", got)
	}

	// Terminal duplicate: redelivered result events must not re-echo.
	releaseExecutor(p.bobExec)
	row := waitForTaskState(t, p.aliceDB, "outbound", accepted.TaskID, TaskStateCompleted)
	sink.waitForCount(t, accepted.TaskID, EventKindResult, 1)
	result := TaskExecutionResult{TaskID: accepted.TaskID, State: TaskStateCompleted, Revision: row.Revision, Content: "remote result"}
	resultPayload := TaskEventPayload{MessageID: req.MessageID, TaskID: accepted.TaskID, State: result.State, Revision: result.Revision, Result: &result}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			publishManualEvent(t, p, fmt.Sprintf("manual-result-dupe-%d", i), MessageID(fmt.Sprintf("msg_dupe_event_result_%d", i)), accepted.TaskID, row.Revision, EventKindResult, resultPayload)
		}(i)
	}
	wg.Wait()
	time.Sleep(400 * time.Millisecond)
	if got := sink.countFor(accepted.TaskID, EventKindResult); got != 1 {
		t.Fatalf("result delivered downstream %d times under redelivery, want 1", got)
	}
	after, err := p.aliceDB.GetByDirectionTaskID(context.Background(), "outbound", accepted.TaskID)
	if err != nil {
		t.Fatalf("alice row: %v", err)
	}
	if after.State != TaskStateCompleted || !after.Terminal || after.Revision != row.Revision {
		t.Fatalf("duplicate deliveries mutated terminal task = %#v", after)
	}
}

// The delivery claim itself is atomic: exactly one of many concurrent
// consumers wins, and a released claim can be retried.
func TestTryMarkEventDeliveredConcurrentClaim(t *testing.T) {
	store, err := OpenTaskStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenTaskStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	ctx := context.Background()
	var wg sync.WaitGroup
	var won int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			claimed, err := store.TryMarkEventDelivered(ctx, "task_claim", 3, EventKindResult)
			if err != nil {
				t.Errorf("TryMarkEventDelivered: %v", err)
				return
			}
			if claimed {
				atomic.AddInt32(&won, 1)
			}
		}()
	}
	wg.Wait()
	if got := atomic.LoadInt32(&won); got != 1 {
		t.Fatalf("concurrent claims won = %d, want exactly 1", got)
	}
	if err := store.UnmarkEventDelivered(ctx, "task_claim", 3, EventKindResult); err != nil {
		t.Fatalf("UnmarkEventDelivered: %v", err)
	}
	claimed, err := store.TryMarkEventDelivered(ctx, "task_claim", 3, EventKindResult)
	if err != nil || !claimed {
		t.Fatalf("re-claim after unmark = (%v, %v), want (true, nil)", claimed, err)
	}
}

// Scenario: the per-minute quota is exhausted; the over-quota event is
// deferred and delivered downstream once the window reopens.
func TestA2AIntegrationDeferredEventRecoveredAfterQuotaWindow(t *testing.T) {
	srv := runEmbeddedNATS(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	aliceNode, err := Connect(ctx, NodeConfig{Config: Config{NATSURL: srv.ClientURL(), AgentID: "eve-local"}})
	if err != nil {
		t.Fatalf("connect alice: %v", err)
	}
	bobNode, err := Connect(ctx, NodeConfig{Config: Config{NATSURL: srv.ClientURL(), AgentID: "adam-n200"}})
	if err != nil {
		t.Fatalf("connect bob: %v", err)
	}
	aliceDB, err := OpenTaskStore(t.TempDir())
	if err != nil {
		t.Fatalf("alice task store: %v", err)
	}
	sink := &recordingSink{}
	aliceExec := newIntegrationExecutor(aliceDB, "eve-local")
	alice, err := StartTransport(ctx, TransportConfig{Node: aliceNode, Tasks: aliceDB, Executor: aliceExec, Config: Config{NATSURL: srv.ClientURL(), AgentID: "eve-local"}, EventSink: sink.deliver, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("start alice: %v", err)
	}
	t.Cleanup(func() { alice.Stop(); aliceNode.Close(); bobNode.Close(); _ = aliceDB.Close() })
	if _, err := aliceDB.CreateOutbound(ctx, TaskRow{MessageID: "msg_defer_quota", FromAgent: "eve-local", ToAgent: "adam-n200", State: TaskStateSubmitted}); err != nil {
		t.Fatalf("CreateOutbound: %v", err)
	}

	pub := NewPublisher(bobNode, nil, "adam-n200", 1)
	defer pub.Close()
	pub.rate.window = 150 * time.Millisecond
	if err := pub.PublishAccepted(ctx, "eve-local", "msg_defer_quota", "task_defer_quota", 1); err != nil {
		t.Fatalf("publish accepted: %v", err)
	}
	waitForOutboundAccepted(t, aliceDB, "msg_defer_quota")

	start := time.Now()
	if err := pub.PublishResult(ctx, "eve-local", TaskExecutionResult{TaskID: "task_defer_quota", State: TaskStateCompleted, Revision: 2, Content: "done"}, "msg_defer_quota"); err != nil {
		t.Fatalf("over-quota result publish must be deferred, not rejected: %v", err)
	}
	if got := pub.DeferredEvents(); got != 1 {
		t.Fatalf("deferred events = %d, want 1 while quota is exhausted", got)
	}
	waitForTaskState(t, aliceDB, "outbound", "task_defer_quota", TaskStateCompleted)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("deferred result took %v to become visible downstream", elapsed)
	}
	sink.waitForCount(t, "task_defer_quota", EventKindResult, 1)
	if got := pub.DeferredEvents(); got != 0 {
		t.Fatalf("deferred events = %d after quota recovery, want 0", got)
	}
}

// Scenario: events that arrive after the task reached a terminal state must
// neither roll the state back nor trigger another downstream echo.
func TestA2AIntegrationLateEventAfterTerminalDoesNotRegress(t *testing.T) {
	sink := &recordingSink{}
	p := newIntegrationPairWithSink(t, 0, sink.deliver)
	req := integrationRequest("msg_late")
	if _, err := p.alice.SendTask(context.Background(), req); err != nil {
		t.Fatalf("SendTask: %v", err)
	}
	accepted := waitForOutboundAccepted(t, p.aliceDB, req.MessageID)
	releaseExecutor(p.bobExec)
	row := waitForTaskState(t, p.aliceDB, "outbound", accepted.TaskID, TaskStateCompleted)
	sink.waitForCount(t, accepted.TaskID, EventKindResult, 1)

	// Late progress event with an older revision.
	publishManualEvent(t, p, "manual-late-status", "msg_late_status", accepted.TaskID, 1, EventKindStatus,
		TaskEventPayload{TaskID: accepted.TaskID, State: TaskStateWorking, Revision: 1, Content: "late progress"})
	// Late duplicate of the terminal result itself.
	lateResult := TaskExecutionResult{TaskID: accepted.TaskID, State: TaskStateCompleted, Revision: row.Revision, Content: "late duplicate"}
	publishManualEvent(t, p, "manual-late-result", "msg_late_result", accepted.TaskID, row.Revision, EventKindResult,
		TaskEventPayload{MessageID: req.MessageID, TaskID: accepted.TaskID, State: lateResult.State, Revision: lateResult.Revision, Result: &lateResult})
	time.Sleep(400 * time.Millisecond)

	after, err := p.aliceDB.GetByDirectionTaskID(context.Background(), "outbound", accepted.TaskID)
	if err != nil {
		t.Fatalf("alice row: %v", err)
	}
	if after.State != TaskStateCompleted || !after.Terminal || after.Revision != row.Revision {
		t.Fatalf("late events regressed terminal task = %#v", after)
	}
	if got := sink.countFor(accepted.TaskID, EventKindStatus); got != 0 {
		t.Fatalf("late status event echoed downstream %d times, want 0", got)
	}
	if got := sink.countFor(accepted.TaskID, EventKindResult); got != 1 {
		t.Fatalf("late result re-echoed downstream (total %d), want exactly 1", got)
	}
}

// Scenario: shutdown with a task still executing. The transport must stop
// within 5s, leave a queryable terminal state, and converge the delegator.
func TestA2AIntegrationShutdownFinalizesInflightTask(t *testing.T) {
	sink := &recordingSink{}
	p := newIntegrationPairWithSink(t, 0, sink.deliver)
	req := integrationRequest("msg_shutdown")
	if _, err := p.alice.SendTask(context.Background(), req); err != nil {
		t.Fatalf("SendTask: %v", err)
	}
	<-p.bobExec.started
	accepted := waitForOutboundAccepted(t, p.aliceDB, req.MessageID)

	start := time.Now()
	p.bob.Stop()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("transport stop took %v, want < 5s", elapsed)
	}

	bobRow, err := p.bobDB.GetByDirectionTaskID(context.Background(), "inbound", accepted.TaskID)
	if err != nil {
		t.Fatalf("bob row after stop: %v", err)
	}
	if !bobRow.Terminal || bobRow.State != TaskStateCanceled {
		t.Fatalf("in-flight task after stop = state %s terminal %v, want queryable terminal canceled", bobRow.State, bobRow.Terminal)
	}
	aliceRow := waitForTaskState(t, p.aliceDB, "outbound", accepted.TaskID, TaskStateCanceled)
	if !aliceRow.Terminal {
		t.Fatalf("delegator row not terminal after executor shutdown: %#v", aliceRow)
	}
	sink.waitForCount(t, accepted.TaskID, EventKindResult, 1)
	releaseExecutor(p.bobExec)
}

// Scenario: a process restarts with tasks left non-terminal by the previous
// run. Recovery must fail them explicitly and notify the delegator; nothing
// may stay in a working state.
func TestA2AIntegrationRestartFailsOpenInboundTasks(t *testing.T) {
	srv := runEmbeddedNATS(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	aliceNode, err := Connect(ctx, NodeConfig{Config: Config{NATSURL: srv.ClientURL(), AgentID: "eve-local"}})
	if err != nil {
		t.Fatalf("connect alice: %v", err)
	}
	bobNode, err := Connect(ctx, NodeConfig{Config: Config{NATSURL: srv.ClientURL(), AgentID: "adam-n200"}})
	if err != nil {
		t.Fatalf("connect bob: %v", err)
	}
	aliceDB, err := OpenTaskStore(t.TempDir())
	if err != nil {
		t.Fatalf("alice task store: %v", err)
	}
	bobDB, err := OpenTaskStore(t.TempDir())
	if err != nil {
		t.Fatalf("bob task store: %v", err)
	}
	// Orphaned in-flight state as a crashed process would leave it.
	if _, err := bobDB.AdmitInbound(ctx, TaskRow{TaskID: "task_orphan", MessageID: "msg_orphan", FromAgent: "eve-local", ToAgent: "adam-n200", ExecutorAgent: "adam-n200", State: TaskStateWorking, Revision: 1}); err != nil {
		t.Fatalf("seed inbound orphan: %v", err)
	}
	if _, err := aliceDB.CreateOutbound(ctx, TaskRow{TaskID: "task_orphan", MessageID: "msg_orphan", FromAgent: "eve-local", ToAgent: "adam-n200", ExecutorAgent: "adam-n200", State: TaskStateWorking, Revision: 1}); err != nil {
		t.Fatalf("seed outbound orphan: %v", err)
	}

	sink := &recordingSink{}
	aliceExec := newIntegrationExecutor(aliceDB, "eve-local")
	alice, err := StartTransport(ctx, TransportConfig{Node: aliceNode, Tasks: aliceDB, Executor: aliceExec, Config: Config{NATSURL: srv.ClientURL(), AgentID: "eve-local"}, EventSink: sink.deliver, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("start alice: %v", err)
	}
	bobExec := newIntegrationExecutor(bobDB, "adam-n200")
	bob, err := StartTransport(ctx, TransportConfig{Node: bobNode, Tasks: bobDB, Executor: bobExec, Config: Config{NATSURL: srv.ClientURL(), AgentID: "adam-n200"}, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("start bob: %v", err)
	}
	t.Cleanup(func() {
		alice.Stop()
		bob.Stop()
		aliceNode.Close()
		bobNode.Close()
		_ = aliceDB.Close()
		_ = bobDB.Close()
	})

	bobRow := waitForTaskState(t, bobDB, "inbound", "task_orphan", TaskStateFailed)
	if !bobRow.Terminal || bobRow.Error.Code != ErrorInternal {
		t.Fatalf("orphan inbound after restart = state %s terminal %v error %s, want terminal failed/internal", bobRow.State, bobRow.Terminal, bobRow.Error.Code)
	}
	aliceRow := waitForTaskState(t, aliceDB, "outbound", "task_orphan", TaskStateFailed)
	if !aliceRow.Terminal {
		t.Fatalf("delegator orphan row not terminal after executor restart: %#v", aliceRow)
	}
	sink.waitForCount(t, "task_orphan", EventKindResult, 1)
}

// The deferred queue is bounded, so sustained quota pressure cannot grow
// resident memory without limit; terminal events evict stale progress events.
func TestDeferredEventQueueBoundedUnderSustainedPressure(t *testing.T) {
	node := connectedTestNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := EnsureStreams(ctx, node); err != nil {
		t.Fatalf("EnsureStreams: %v", err)
	}
	pub := NewPublisher(node, nil, "adam-n200", 1)
	defer pub.Close()
	pub.rate.window = time.Hour // nothing flushes during this test
	if err := pub.PublishStatus(ctx, "eve-local", "task_pressure_seed", 1, TaskStateWorking, "", TaskError{}); err != nil {
		t.Fatalf("seed publish: %v", err)
	}
	for i := 0; i < 3*defaultDeferredEventCap; i++ {
		if err := pub.PublishStatus(ctx, "eve-local", TaskID(fmt.Sprintf("task_pressure_%d", i)), 1, TaskStateWorking, "progress", TaskError{}); err != nil {
			t.Fatalf("publish %d: %v", i, err)
		}
	}
	if got := pub.DeferredEvents(); got > defaultDeferredEventCap {
		t.Fatalf("deferred queue = %d, exceeds cap %d", got, defaultDeferredEventCap)
	}
	if got := pub.rate.droppedCount(); got == 0 {
		t.Fatal("expected drops once the deferred queue cap was reached")
	}
	// A terminal event still gets in by evicting a stale progress event.
	if err := pub.PublishResult(ctx, "eve-local", TaskExecutionResult{TaskID: "task_pressure_terminal", State: TaskStateCompleted, Revision: 1, Content: "done"}, "msg_pressure_terminal"); err != nil {
		t.Fatalf("terminal publish under pressure: %v", err)
	}
	pub.rate.mu.Lock()
	_, terminalQueued := pub.rate.queued[ResultEventNatsMsgID("adam-n200", "eve-local", "task_pressure_terminal")]
	queued := len(pub.rate.queue)
	pub.rate.mu.Unlock()
	if !terminalQueued {
		t.Fatal("terminal event was dropped while stale progress events filled the queue")
	}
	if queued > defaultDeferredEventCap {
		t.Fatalf("deferred queue = %d after terminal eviction, exceeds cap %d", queued, defaultDeferredEventCap)
	}
}

// Same task/kind/revision deferred twice coalesces to one queued entry, and
// the latest payload is what gets flushed.
func TestDeferredEventCoalescesSameTaskRevision(t *testing.T) {
	node := connectedTestNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := EnsureStreams(ctx, node); err != nil {
		t.Fatalf("EnsureStreams: %v", err)
	}
	pub := NewPublisher(node, nil, "adam-n200", 1)
	defer pub.Close()
	pub.rate.window = 150 * time.Millisecond
	if err := pub.PublishStatus(ctx, "eve-local", "task_coalesce", 1, TaskStateWorking, "v1", TaskError{}); err != nil {
		t.Fatalf("first publish: %v", err)
	}
	if err := pub.PublishStatus(ctx, "eve-local", "task_coalesce", 2, TaskStateWorking, "v2-stale", TaskError{}); err != nil {
		t.Fatalf("second publish: %v", err)
	}
	if err := pub.PublishStatus(ctx, "eve-local", "task_coalesce", 2, TaskStateWorking, "v2-latest", TaskError{}); err != nil {
		t.Fatalf("third publish: %v", err)
	}
	if got := pub.DeferredEvents(); got != 1 {
		t.Fatalf("deferred events = %d, want 1 after coalescing same task/revision", got)
	}
	deadline := time.Now().Add(3 * time.Second)
	for pub.DeferredEvents() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	stream, err := node.JetStream().Stream(ctx, StreamEvents)
	if err != nil {
		t.Fatalf("StreamEvents: %v", err)
	}
	raw, err := stream.GetLastMsgForSubject(ctx, EventSubject("adam-n200", "eve-local", "task_coalesce", EventKindStatus))
	if err != nil {
		t.Fatalf("GetLastMsgForSubject: %v", err)
	}
	var env Envelope
	if err := json.Unmarshal(raw.Data, &env); err != nil {
		t.Fatalf("envelope: %v", err)
	}
	var payload TaskEventPayload
	if err := json.Unmarshal(env.Payload, &payload); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if payload.Content != "v2-latest" {
		t.Fatalf("flushed deferred content = %q, want latest coalesced payload %q", payload.Content, "v2-latest")
	}
}

// The normal single-task chain keeps its event order and final state, and
// events become visible downstream well within the 800ms P95 budget.
func TestA2AIntegrationEventChainOrderAndLatency(t *testing.T) {
	sink := &recordingSink{}
	p := newIntegrationPairWithSink(t, 0, sink.deliver)
	releaseExecutor(p.bobExec)
	for i := 0; i < 5; i++ {
		msgID := MessageID(fmt.Sprintf("msg_latency_%d", i))
		start := time.Now()
		if _, err := p.alice.SendTask(context.Background(), integrationRequest(msgID)); err != nil {
			t.Fatalf("SendTask %d: %v", i, err)
		}
		accepted := waitForOutboundAccepted(t, p.aliceDB, msgID)
		sink.waitForCount(t, accepted.TaskID, EventKindResult, 1)
		if elapsed := time.Since(start); elapsed > 800*time.Millisecond {
			t.Fatalf("task %d event chain took %v, exceeds the 800ms downstream-visibility budget", i, elapsed)
		}
		row := waitForTaskState(t, p.aliceDB, "outbound", accepted.TaskID, TaskStateCompleted)
		if !row.Terminal {
			t.Fatalf("task %d not terminal after result: %#v", i, row)
		}
		events, err := p.aliceDB.ReplayEvents(context.Background(), accepted.TaskID, 0)
		if err != nil {
			t.Fatalf("ReplayEvents: %v", err)
		}
		var kinds []string
		for _, event := range events {
			kinds = append(kinds, event.EventType)
		}
		want := []string{"accepted", "result"}
		if fmt.Sprint(kinds) != fmt.Sprint(want) {
			t.Fatalf("task %d event sequence = %v, want %v", i, kinds, want)
		}
	}
}
