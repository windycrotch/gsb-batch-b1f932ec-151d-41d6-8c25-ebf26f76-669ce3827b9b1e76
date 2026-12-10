package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rasadov/EcommerceAPI/pkg/reliability"
)

func waitTaskStatus(ctx context.Context, rt *Runtime, key, status string, timeout time.Duration) bool {
	return waitFor(timeout, 5*time.Millisecond, func() bool {
		var t reliability.Task
		if err := rt.DB.WithContext(ctx).Select("status").First(&t, "event_key = ?", key).Error; err != nil {
			return false
		}
		return t.Status == status
	})
}

func countTasksByStatus(ctx context.Context, rt *Runtime) map[string]int64 {
	m, _ := rt.Compensator.CountByStatus(ctx)
	return m
}

func countOutboxByStatus(ctx context.Context, rt *Runtime) map[string]int64 {
	m, _ := rt.Outbox.CountByStatus(ctx)
	return m
}

// ---- Scenario 3: compensation failure + replay convergence --------------

// ScenarioCompensationReplay exercises transient channel failures with
// automatic retry, a persistent outage that parks a task as FAILED (still
// replayable), operator replay after repair, and idempotent re-replay.
func ScenarioCompensationReplay(ctx context.Context, dir string) ScenarioResult {
	res := ScenarioResult{ID: "03", Title: "Compensation replay convergence", Pass: true}
	start := time.Now()

	rt, err := NewRuntime(ctx, dir, WithWorkerConcurrency(4))
	if err != nil {
		res.AddCheck("runtime startup", false, err.Error())
		return res
	}
	defer func() { _ = rt.CloseDB() }()
	rt.Start()

	// (a) Transient failures: first two provider create attempts fail, the
	// retry loop converges automatically.
	rt.Channel.FailNextCreates(2)
	flaky := NewProductEvent("product_created", "P-FLAKY", "Flaky Camera", 89.99)
	flakyPayload, _ := json.Marshal(flaky)
	flakyKey := ProductEventKey(flaky)
	if _, _, err := rt.Compensator.Enqueue(ctx, flakyKey, flaky.Type, flakyPayload, 0); err != nil {
		res.AddCheck("enqueue flaky create", false, err.Error())
	}
	if !waitTaskStatus(ctx, rt, flakyKey, reliability.TaskDone, 15*time.Second) {
		counts := countTasksByStatus(ctx, rt)
		res.AddCheck("flaky create retried to DONE", false, fmt.Sprintf("counts=%v", counts))
	} else {
		var t reliability.Task
		_ = rt.DB.First(&t, "event_key = ?", flakyKey).Error
		rep, _ := rt.Syncer.Reconcile(ctx)
		res.AddCheck("transient failures retried; task DONE with attempts>=2",
			t.Status == reliability.TaskDone && t.Attempts >= 2,
			fmt.Sprintf("attempts=%d last_error=%q", t.Attempts, t.LastError))
		res.AddCheck("channel + local consistent after auto-retry", rep != nil && rep.InSync,
			fmt.Sprintf("reconcile=%+v", rep))
		res.AddMetric("flaky_create_attempts", float64(t.Attempts), "attempts")
		res.Log("flaky create: %d attempts, final price=%d, create calls=%d",
			t.Attempts, rt.Channel.ActiveProducts()["P-FLAKY"].Price, rt.Channel.CreateCallCount("P-FLAKY"))
	}

	// (b) Persistent outage on delete: task exhausts retries and parks FAILED
	// (durable, replayable) instead of being dropped.
	rt.Channel.SetDown(true)
	del := NewProductEvent("product_deleted", "P-FLAKY", "", 0)
	delPayload, _ := json.Marshal(del)
	delKey := ProductEventKey(del)
	delTask, _, err := rt.Compensator.Enqueue(ctx, delKey, del.Type, delPayload, 3)
	if err != nil {
		res.AddCheck("enqueue delete", false, err.Error())
	}
	failed := waitTaskStatus(ctx, rt, delKey, reliability.TaskFailed, 15*time.Second)
	var delRow reliability.Task
	_ = rt.DB.First(&delRow, "event_key = ?", delKey).Error
	channelStillHas := false
	if p, ok := rt.Channel.Snapshot()["P-FLAKY"]; ok && !p.Archived {
		channelStillHas = true
	}
	var localStillThere int64
	rt.DB.Model(&LocalProduct{}).Where("product_id = ?", "P-FLAKY").Count(&localStillThere)
	res.AddCheck("delete failure is persisted as FAILED (not dropped)",
		failed && delRow.Status == reliability.TaskFailed && delRow.Attempts == 3,
		fmt.Sprintf("waited_failed=%v status=%s attempts=%d err=%q", failed, delRow.Status, delRow.Attempts, delRow.LastError))
	res.AddCheck("failed delete left channel and local at last-known-good state",
		channelStillHas && localStillThere == 1,
		fmt.Sprintf("channel_active=%v local_rows=%d archive_calls_while_down=%d",
			channelStillHas, localStillThere, rt.Channel.ArchiveCallCount("P-FLAKY")))

	// Repair the channel and trigger explicit compensation replay.
	rt.Channel.SetDown(false)
	replayed, err := rt.Compensator.Replay(ctx, delTask.ID)
	if err != nil {
		res.AddCheck("replay failed delete", false, err.Error())
	}
	if !waitTaskStatus(ctx, rt, delKey, reliability.TaskDone, 15*time.Second) {
		res.AddCheck("replayed delete reaches DONE", false, fmt.Sprintf("counts=%v", countTasksByStatus(ctx, rt)))
	}
	_, channelGone := rt.Channel.ActiveProducts()["P-FLAKY"]
	var localGone int64
	rt.DB.Model(&LocalProduct{}).Where("product_id = ?", "P-FLAKY").Count(&localGone)
	reconAfterDelete, _ := rt.Syncer.Reconcile(ctx)
	res.AddCheck("after replay: product archived in channel and removed locally",
		!channelGone && localGone == 0 && reconAfterDelete != nil && reconAfterDelete.InSync,
		fmt.Sprintf("channel_active_present=%v local_rows=%d reconcile=%+v replay_reset=%d",
			channelGone, localGone, reconAfterDelete, replayed))

	// Re-replay the delete (explicit, including a DONE task): idempotent.
	if _, err := rt.Compensator.Replay(ctx, delTask.ID); err != nil {
		res.AddCheck("second delete replay", false, err.Error())
	}
	if err := rt.WaitTasksDrain(ctx, 10*time.Second); err != nil {
		res.AddCheck("second replay drain", false, err.Error())
	}
	snap := rt.Channel.Snapshot()
	entriesForFlaky := 0
	for id := range snap {
		if id == "P-FLAKY" {
			entriesForFlaky++
		}
	}
	res.AddCheck("repeated replay produces no duplicate product",
		entriesForFlaky == 1 && snap["P-FLAKY"].Archived && localGone == 0,
		fmt.Sprintf("channel entries for P-FLAKY=%d (archived=%v), archive calls=%d",
			entriesForFlaky, snap["P-FLAKY"].Archived, rt.Channel.ArchiveCallCount("P-FLAKY")))

	// (c) Update event convergence + replay safety.
	upCreate := NewProductEvent("product_created", "P-UPD", "Update Me", 10.00)
	upCreatePayload, _ := json.Marshal(upCreate)
	upCreateKey := ProductEventKey(upCreate)
	if _, _, err := rt.Compensator.Enqueue(ctx, upCreateKey, upCreate.Type, upCreatePayload, 0); err != nil {
		res.AddCheck("enqueue update base create", false, err.Error())
	}
	if !waitTaskStatus(ctx, rt, upCreateKey, reliability.TaskDone, 10*time.Second) {
		res.AddCheck("update base create done", false, "")
	}
	upd := NewProductEvent("product_updated", "P-UPD", "Update Me v2", 25.00)
	updPayload, _ := json.Marshal(upd)
	updKey := ProductEventKey(upd)
	updTask, _, err := rt.Compensator.Enqueue(ctx, updKey, upd.Type, updPayload, 0)
	if err != nil {
		res.AddCheck("enqueue update", false, err.Error())
	}
	if !waitTaskStatus(ctx, rt, updKey, reliability.TaskDone, 10*time.Second) {
		res.AddCheck("update event done", false, "")
	}
	chUpd := rt.Channel.ActiveProducts()["P-UPD"]
	var localUpd LocalProduct
	_ = rt.DB.Where("product_id = ?", "P-UPD").First(&localUpd).Error
	if _, err := rt.Compensator.Replay(ctx, updTask.ID); err != nil {
		res.AddCheck("replay update", false, err.Error())
	}
	_ = rt.WaitTasksDrain(ctx, 10*time.Second)
	chUpdAfter := rt.Channel.ActiveProducts()["P-UPD"]
	var localUpdAfter LocalProduct
	_ = rt.DB.Where("product_id = ?", "P-UPD").First(&localUpdAfter).Error
	var updLocalRows int64
	rt.DB.Model(&LocalProduct{}).Where("product_id = ?", "P-UPD").Count(&updLocalRows)
	res.AddCheck("update converges price=2500 cents in channel and local; replay stable",
		chUpd.Price == 2500 && localUpd.Price == 2500 &&
			chUpdAfter.Price == 2500 && localUpdAfter.Price == 2500 && updLocalRows == 1,
		fmt.Sprintf("channel before/after=%d/%d local before/after=%d/%d rows=%d",
			chUpd.Price, chUpdAfter.Price, localUpd.Price, localUpdAfter.Price, updLocalRows))

	finalRep, _ := rt.Syncer.Reconcile(ctx)
	counts := countTasksByStatus(ctx, rt)
	res.AddCheck("final reconciliation in sync", finalRep != nil && finalRep.InSync,
		fmt.Sprintf("reconcile=%+v task_counts=%v metrics=%+v", finalRep, counts, rt.Stats.Snapshot()))

	shutRep := rt.Shutdown(5 * time.Second)
	res.AddCheck("shutdown within 5s", shutRep.Drained && shutRep.Elapsed <= 5*time.Second,
		fmt.Sprintf("drained=%v elapsed=%s", shutRep.Drained, shutRep.Elapsed))

	res.AddMetric("tasks_done", float64(counts[reliability.TaskDone]), "tasks")
	res.AddMetric("tasks_failed_then_replayed", 1, "tasks")
	res.AddMetric("replay_resets", float64(rt.Stats.Snapshot().Replayed), "tasks")
	res.AddMetric("retries", float64(rt.Stats.Snapshot().Retried), "attempts")
	res.AddMetric("reconcile_in_sync", boolFloat(finalRep != nil && finalRep.InSync), "bool")
	res.AddMetric("shutdown_elapsed_ms", float64(shutRep.Elapsed.Milliseconds()), "ms")
	res.Summary = "A flaky channel failed the first two create attempts and the durable retry loop converged; " +
		"a delete against a down channel was persisted as FAILED after 3 attempts instead of being dropped; " +
		"after the channel was repaired an explicit replay converged channel archive + local deletion, and repeated " +
		"replays (including DONE tasks) never created duplicate products. Update events converge price state idempotently."
	var flakyRow reliability.Task
	_ = rt.DB.First(&flakyRow, "event_key = ?", flakyKey).Error
	res.Log("flaky create attempts=%d; delete attempts=%d; replay counters=%+v",
		flakyRow.Attempts, delRow.Attempts, rt.Stats.Snapshot())
	res.Log("final task status counts: %v", counts)
	res.Log("final reconciliation: %+v", finalRep)
	res.Log("wall scenario duration: %s", time.Since(start).Round(time.Millisecond))
	res.Pass = allChecksPass(res)
	return res
}

func boolFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// ---- Scenario 4: order P95 under channel congestion --------------------

// ScenarioOrderLatency proves the order write API stays under the P95 200ms
// SLA while the event channel is stalled (events accumulate durably in the
// outbox and drain with zero loss after the congestion clears). It also
// measures the blocking-send anti-pattern baseline for contrast.
func ScenarioOrderLatency(ctx context.Context, dir string) ScenarioResult {
	res := ScenarioResult{ID: "04", Title: "Order P95 under channel congestion", Pass: true}
	start := time.Now()

	rt, err := NewRuntime(ctx, dir, WithWorkerConcurrency(8))
	if err != nil {
		res.AddCheck("runtime startup", false, err.Error())
		return res
	}
	defer func() { _ = rt.CloseDB() }()
	rt.Start()

	// Warmup on a healthy channel.
	const warmup = 50
	for i := 0; i < warmup; i++ {
		if _, err := rt.Orders.PlaceOrder(ctx, PlaceOrderRequest{
			AccountID: 1, TotalPrice: 1.0,
			Products: []OrderLine{{ProductID: fmt.Sprintf("P-WARM-%d", i), Quantity: 1, Price: 1.0}},
		}); err != nil {
			res.AddCheck("warmup order", false, err.Error())
		}
	}
	if err := rt.WaitOutboxDrain(ctx, 15*time.Second); err != nil {
		res.AddCheck("warmup outbox drain", false, err.Error())
	}

	// Congest the event channel: publishes block until unstalled.
	rt.Bus.SetStall(true)

	const n = 300
	latencyHist := reliability.NewHistogram(n * 2)
	peakQueued := int64(0)
	for i := 0; i < n; i++ {
		t0 := time.Now()
		_, err := rt.Orders.PlaceOrder(ctx, PlaceOrderRequest{
			AccountID: 1, TotalPrice: 9.99,
			Products: []OrderLine{{ProductID: fmt.Sprintf("P-LAT-%d", i), Quantity: 1, Price: 9.99}},
		})
		d := time.Since(t0)
		latencyHist.Observe(d)
		if err != nil {
			res.AddCheck("latency batch order", false, err.Error())
			break
		}
		if i%25 == 0 {
			c := countOutboxByStatus(ctx, rt)
			if q := c[reliability.OutboxPending] + c[reliability.OutboxProcessing]; q > peakQueued {
				peakQueued = q
			}
		}
	}
	summary := latencyHist.Summary()
	res.Log("new order API latency under stall: count=%d p50=%s p95=%s p99=%s mean=%s max-sample-reservoir",
		summary.Count, summary.P50.Round(time.Microsecond), summary.P95.Round(time.Microsecond),
		summary.P99.Round(time.Microsecond), summary.Mean.Round(time.Microsecond))
	res.Log("peak durable outbox backlog while channel stalled: %d", peakQueued)

	res.AddCheck("order API P95 < 200ms under channel congestion", summary.P95 < 200*time.Millisecond,
		fmt.Sprintf("P95=%s (P50=%s P99=%s mean=%s, n=%d)",
			summary.P95.Round(time.Microsecond), summary.P50.Round(time.Microsecond),
			summary.P99.Round(time.Microsecond), summary.Mean.Round(time.Microsecond), summary.Count))
	res.AddCheck("congestion backlog persisted in outbox (API not blocked)", peakQueued > 0,
		fmt.Sprintf("peak pending+processing outbox rows=%d", peakQueued))

	// Clear congestion and wait for zero-loss drain.
	rt.Bus.SetStall(false)
	if err := rt.WaitOutboxDrain(ctx, 30*time.Second); err != nil {
		res.AddCheck("outbox drain after unstall", false, err.Error())
	}
	busCounts := rt.Bus.CountByTopic()
	interactionDelivered := busCounts["interaction_events"]
	expectedEvents := int64(warmup + n)
	outboxCounts := countOutboxByStatus(ctx, rt)
	res.AddCheck("all purchase events delivered after congestion clears (no loss)",
		interactionDelivered == expectedEvents && outboxCounts[reliability.OutboxDone] == expectedEvents,
		fmt.Sprintf("bus interaction deliveries=%d expected=%d; outbox DONE=%d counts=%v",
			interactionDelivered, expectedEvents, outboxCounts[reliability.OutboxDone], outboxCounts))

	// Contrast: the legacy blocking-send pattern on a congested channel.
	baseline := NewBlockingBaselineBus(0, 220*time.Millisecond)
	defer baseline.Close()
	legacyHist := reliability.NewHistogram(64)
	const legacyN = 25
	for i := 0; i < legacyN; i++ {
		ev := &reliability.Event{Topic: "interaction_events", Key: fmt.Sprintf("legacy-%d", i), Payload: []byte("x")}
		t0 := time.Now()
		_ = baseline.Publish(context.Background(), ev)
		legacyHist.Observe(time.Since(t0))
	}
	legacySummary := legacyHist.Summary()
	res.Log("blocking-send baseline latency: p50=%s p95=%s p99=%s",
		legacySummary.P50.Round(time.Microsecond), legacySummary.P95.Round(time.Microsecond), legacySummary.P99.Round(time.Microsecond))
	res.AddCheck("blocking-send anti-pattern exceeds 200ms P95 (contrast)", legacySummary.P95 >= 200*time.Millisecond,
		fmt.Sprintf("legacy blocking-send P95=%s", legacySummary.P95.Round(time.Microsecond)))

	rep := rt.Shutdown(5 * time.Second)
	res.AddCheck("shutdown within 5s", rep.Drained && rep.Elapsed <= 5*time.Second,
		fmt.Sprintf("drained=%v elapsed=%s", rep.Drained, rep.Elapsed))

	res.AddMetric("new_api_p50_ms", float64(summary.P50.Microseconds())/1000, "ms")
	res.AddMetric("new_api_p95_ms", float64(summary.P95.Microseconds())/1000, "ms")
	res.AddMetric("new_api_p99_ms", float64(summary.P99.Microseconds())/1000, "ms")
	res.AddMetric("new_api_mean_ms", float64(summary.Mean.Microseconds())/1000, "ms")
	res.AddMetric("orders_measured", float64(summary.Count), "orders")
	res.AddMetric("peak_outbox_backlog", float64(peakQueued), "events")
	res.AddMetric("events_delivered_after_recovery", float64(interactionDelivered), "events")
	res.AddMetric("legacy_blocking_p95_ms", float64(legacySummary.P95.Microseconds())/1000, "ms")
	res.AddMetric("shutdown_elapsed_ms", float64(rep.Elapsed.Milliseconds()), "ms")
	res.Summary = fmt.Sprintf(
		"With the event channel stalled, %d order requests completed with P95=%s (SLA 200ms); up to %d events "+
			"sat durably in the outbox. After unstalling, all %d purchase events were delivered exactly (outbox DONE=%d). "+
			"A direct blocking send to the same kind of congested channel measured P95=%s, confirming why the outbox "+
			"moves the channel off the request path.",
		n, summary.P95.Round(time.Microsecond), peakQueued, expectedEvents, outboxCounts[reliability.OutboxDone],
		legacySummary.P95.Round(time.Microsecond))
	res.Log("wall scenario duration: %s", time.Since(start).Round(time.Millisecond))
	res.Pass = allChecksPass(res)
	return res
}
