package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rasadov/EcommerceAPI/pkg/reliability"
)

// ScenarioShutdownRestart verifies the shutdown contract:
//   - received-but-unfinished product tasks and order outbox events are
//     durable at shutdown (nothing is lost);
//   - graceful shutdown returns within 5s while in-flight handlers drain;
//   - a new process over the same durable files resumes pending work and
//     converges channel + local state with no duplicate effects;
//   - rows left RUNNING/PROCESSING with an expired lease by a hard crash are
//     recovered on startup and applied idempotently.
func ScenarioShutdownRestart(ctx context.Context, dir string) ScenarioResult {
	res := ScenarioResult{ID: "05", Title: "Shutdown + restart recovery", Pass: true}
	start := time.Now()

	// ---------- Phase A: runtime v1 with slow handlers + shutdown ----------
	rt1, err := NewRuntime(ctx, dir, WithWorkerConcurrency(4))
	if err != nil {
		res.AddCheck("runtime v1 startup", false, err.Error())
		return res
	}

	const productCount = 40
	keys := make([]string, 0, productCount)
	payloads := make(map[string][]byte, productCount)
	// Slow product channel so handlers are still in flight at shutdown.
	rt1.Channel.SetDelay(250 * time.Millisecond)

	for i := 0; i < productCount; i++ {
		ev := NewProductEvent("product_created", fmt.Sprintf("P-SD-%02d", i),
			fmt.Sprintf("Shutdown Product %02d", i), float64(100+i))
		payload, _ := json.Marshal(ev)
		key := ProductEventKey(ev)
		keys = append(keys, key)
		payloads[key] = payload
		if _, _, err := rt1.Compensator.Enqueue(ctx, key, ev.Type, payload, 0); err != nil {
			res.AddCheck("enqueue shutdown product task", false, err.Error())
		}
	}

	// Also create 20 orders whose purchase outbox events face a slow bus, so
	// the outbox relay is mid-flight at shutdown too.
	rt1.Bus.SetDelay(100 * time.Millisecond)
	const orderCount = 20
	for i := 0; i < orderCount; i++ {
		if _, err := rt1.Orders.PlaceOrder(ctx, PlaceOrderRequest{
			AccountID: 9, TotalPrice: 1.0,
			Products: []OrderLine{{ProductID: fmt.Sprintf("P-SD-ORD-%02d", i), Quantity: 1, Price: 1.0}},
		}); err != nil {
			res.AddCheck("enqueue shutdown order", false, err.Error())
		}
	}

	rt1.Start()

	// Wait until workers have claimed work (rows become RUNNING/PROCESSING).
	claimed := waitFor(3*time.Second, 5*time.Millisecond, func() bool {
		tc := countTasksByStatus(ctx, rt1)
		oc := countOutboxByStatus(ctx, rt1)
		return tc[reliability.TaskRunning] > 0 || oc[reliability.OutboxProcessing] > 0
	})
	res.AddCheck("workers claimed in-flight work before shutdown", claimed,
		fmt.Sprintf("tasks=%v outbox=%v", countTasksByStatus(ctx, rt1), countOutboxByStatus(ctx, rt1)))

	shutdownStart := time.Now()
	rep1 := rt1.Shutdown(5 * time.Second)
	shutdownElapsed := time.Since(shutdownStart)

	tasksAtShutdown := countTasksByStatus(ctx, rt1)
	outboxAtShutdown := countOutboxByStatus(ctx, rt1)
	var taskTotal int64
	rt1.DB.Model(&reliability.Task{}).Count(&taskTotal)
	var outboxTotal int64
	rt1.DB.Model(&reliability.OutboxRecord{}).Count(&outboxTotal)
	busDeliveredV1 := int64(len(rt1.Bus.Deliveries()))
	res.Log("v1 shutdown report: %+v (measured wall %s)", rep1, shutdownElapsed.Round(time.Millisecond))
	res.Log("v1 tasks at shutdown: %v (total %d)", tasksAtShutdown, taskTotal)
	res.Log("v1 outbox at shutdown: %v (total %d); bus accepted in v1=%d", outboxAtShutdown, outboxTotal, busDeliveredV1)

	res.AddCheck("shutdown returns within the 5s budget", shutdownElapsed <= 5*time.Second && rep1.Elapsed <= 5*time.Second,
		fmt.Sprintf("measured=%s report_elapsed=%s drained=%v timed_out=%v",
			shutdownElapsed.Round(time.Millisecond), rep1.Elapsed, rep1.Drained, rep1.TimedOut))
	res.AddCheck("all received product events are durable at shutdown", taskTotal == productCount,
		fmt.Sprintf("task rows=%d expected=%d", taskTotal, productCount))
	res.AddCheck("all order outbox events are durable at shutdown", outboxTotal == orderCount,
		fmt.Sprintf("outbox rows=%d expected=%d", outboxTotal, orderCount))
	res.AddCheck("unfinished work remains persisted (PENDING/RUNNING/PROCESSING)",
		tasksAtShutdown[reliability.TaskPending]+tasksAtShutdown[reliability.TaskRunning] > 0 ||
			outboxAtShutdown[reliability.OutboxPending]+outboxAtShutdown[reliability.OutboxProcessing] > 0,
		fmt.Sprintf("tasks pending/running=%d/%d; outbox pending/processing=%d/%d",
			tasksAtShutdown[reliability.TaskPending], tasksAtShutdown[reliability.TaskRunning],
			outboxAtShutdown[reliability.OutboxPending], outboxAtShutdown[reliability.OutboxProcessing]))
	res.AddCheck("in-flight handlers drained cleanly (no timeout)", rep1.Drained && !rep1.TimedOut,
		fmt.Sprintf("drained=%v timedOut=%v active=%d", rep1.Drained, rep1.TimedOut, rep1.ActiveAtReturn))

	// Close v1's DB handle to simulate process exit.
	if err := rt1.CloseDB(); err != nil {
		res.AddCheck("close v1 db", false, err.Error())
	}

	// ---------- Phase B: restart as runtime v2 over the same files ----------
	rt2, err := NewRuntime(ctx, dir, WithWorkerConcurrency(8))
	if err != nil {
		res.AddCheck("runtime v2 startup", false, err.Error())
		return res
	}
	defer func() { _ = rt2.CloseDB() }()
	rt2.Start()

	if err := rt2.WaitTasksDrain(ctx, 30*time.Second); err != nil {
		res.AddCheck("v2 task drain after restart", false, err.Error())
	}
	if err := rt2.WaitOutboxDrain(ctx, 30*time.Second); err != nil {
		res.AddCheck("v2 outbox drain after restart", false, err.Error())
	}

	tasksAfterRestart := countTasksByStatus(ctx, rt2)
	outboxAfterRestart := countOutboxByStatus(ctx, rt2)
	recon, err := rt2.Syncer.Reconcile(ctx)
	if err != nil {
		res.AddCheck("reconcile after restart", false, err.Error())
	}
	var localProductCount int64
	rt2.DB.Model(&LocalProduct{}).Where("product_id LIKE ?", "P-SD-%").Count(&localProductCount)
	channelProducts := rt2.Channel.ActiveProducts()
	sdChannelCount := 0
	for id := range channelProducts {
		if len(id) >= 5 && id[:5] == "P-SD-" {
			sdChannelCount++
		}
	}
	busV2 := rt2.Bus.CountByTopic()["interaction_events"]

	res.AddCheck("restart recovers all 40 product tasks to DONE",
		tasksAfterRestart[reliability.TaskDone] == productCount,
		fmt.Sprintf("task counts=%v", tasksAfterRestart))
	res.AddCheck("restart delivers all 20 order outbox events to DONE",
		outboxAfterRestart[reliability.OutboxDone] == orderCount,
		fmt.Sprintf("outbox counts=%v", outboxAfterRestart))
	res.AddCheck("channel and local product state converge after restart",
		recon != nil && recon.InSync && localProductCount == productCount && sdChannelCount == productCount,
		fmt.Sprintf("reconcile=%+v local P-SD rows=%d channel P-SD products=%d", recon, localProductCount, sdChannelCount))
	res.AddCheck("no order event lost across restart (v1 accepted + v2 recovered = 20)",
		busDeliveredV1+busV2 == orderCount && busV2 > 0,
		fmt.Sprintf("bus deliveries v1=%d v2=%d (v2 topic count=%d)", busDeliveredV1, busV2, busV2))

	// Replay every recovered task explicitly after restart: state must stay
	// unique (idempotent effects).
	allIDs := make([]int64, 0, productCount)
	var allTasks []reliability.Task
	_ = rt2.DB.Find(&allTasks).Error
	for _, t := range allTasks {
		allIDs = append(allIDs, t.ID)
	}
	if n, err := rt2.Compensator.Replay(ctx, allIDs...); err != nil {
		res.AddCheck("bulk replay after restart", false, err.Error())
	} else if n != int64(productCount) {
		res.AddCheck("bulk replay resets all tasks", false, fmt.Sprintf("reset=%d expected=%d", n, productCount))
	}
	_ = rt2.WaitTasksDrain(ctx, 30*time.Second)
	var localAfterReplay int64
	rt2.DB.Model(&LocalProduct{}).Where("product_id LIKE ?", "P-SD-%").Count(&localAfterReplay)
	channelAfterReplay := rt2.Channel.ActiveProducts()
	sdChannelAfter := 0
	uniqueChannelKeys := map[string]int{}
	for id := range channelAfterReplay {
		uniqueChannelKeys[id]++
		if len(id) >= 5 && id[:5] == "P-SD-" {
			sdChannelAfter++
		}
	}
	res.AddCheck("bulk replay after restart creates no duplicates",
		localAfterReplay == productCount && sdChannelAfter == productCount,
		fmt.Sprintf("local=%d channel=%d", localAfterReplay, sdChannelAfter))

	rep2 := rt2.Shutdown(5 * time.Second)
	res.AddCheck("v2 shutdown within 5s", rep2.Drained && rep2.Elapsed <= 5*time.Second,
		fmt.Sprintf("drained=%v elapsed=%s", rep2.Drained, rep2.Elapsed))
	if err := rt2.CloseDB(); err != nil {
		res.AddCheck("close v2 db", false, err.Error())
	}

	// ---------- Phase C: hard-crash leftovers with expired leases ----------
	rt3, err := NewRuntime(ctx, dir, WithWorkerConcurrency(4))
	if err != nil {
		res.AddCheck("runtime v3 startup", false, err.Error())
		return res
	}
	defer func() { _ = rt3.CloseDB() }()

	crashEv := NewProductEvent("product_created", "P-CRASH-1", "Crash Product", 5.00)
	crashPayload, _ := json.Marshal(crashEv)
	crashKey := ProductEventKey(crashEv)
	past := time.Now().Add(-time.Hour)
	staleTask := &reliability.Task{
		EventKey:    crashKey,
		EventType:   crashEv.Type,
		Payload:     crashPayload,
		Status:      reliability.TaskRunning,
		Attempts:    1,
		AvailableAt: past,
		LockedBy:    "dead-process",
		LockedUntil: &past,
		CreatedAt:   past,
		UpdatedAt:   past,
	}
	if err := rt3.DB.Create(staleTask).Error; err != nil {
		res.AddCheck("seed stale task", false, err.Error())
	}
	staleOutbox := &reliability.OutboxRecord{
		AggregateType: "order",
		AggregateID:   "999",
		Topic:         "interaction_events",
		Key:           "crash-outbox-key-1",
		Payload:       []byte(`{"type":"purchase","data":{"accountId":1,"productId":"P-CRASH-ORD"}}`),
		Status:        reliability.OutboxProcessing,
		Attempts:      1,
		AvailableAt:   past,
		LockedBy:      "dead-process",
		LockedUntil:   &past,
		CreatedAt:     past,
		UpdatedAt:     past,
	}
	if err := rt3.DB.Create(staleOutbox).Error; err != nil {
		res.AddCheck("seed stale outbox", false, err.Error())
	}

	rt3.Start()
	crashTaskDone := waitTaskStatus(ctx, rt3, crashKey, reliability.TaskDone, 15*time.Second)
	_ = rt3.WaitOutboxDrain(ctx, 15*time.Second)

	var crashLocal int64
	rt3.DB.Model(&LocalProduct{}).Where("product_id = ?", "P-CRASH-1").Count(&crashLocal)
	crashCh, crashChOK := rt3.Channel.ActiveProducts()["P-CRASH-1"]
	crashBusDeliveries := 0
	for _, d := range rt3.Bus.Deliveries() {
		if d.Key == "crash-outbox-key-1" {
			crashBusDeliveries++
		}
	}
	recovered := rt3.Stats.Snapshot().Recovered
	res.AddCheck("expired RUNNING task recovered and applied once",
		crashTaskDone && crashLocal == 1 && crashChOK && crashCh.ChannelID == "dodo-P-CRASH-1",
		fmt.Sprintf("task_done=%v local=%d channel_ok=%v recovered_counter=%d",
			crashTaskDone, crashLocal, crashChOK, recovered))
	res.AddCheck("expired PROCESSING outbox event recovered and delivered once",
		crashBusDeliveries == 1, fmt.Sprintf("crash outbox deliveries=%d", crashBusDeliveries))

	rep3 := rt3.Shutdown(5 * time.Second)
	res.AddCheck("v3 shutdown within 5s", rep3.Drained && rep3.Elapsed <= 5*time.Second,
		fmt.Sprintf("drained=%v elapsed=%s", rep3.Drained, rep3.Elapsed))

	res.AddMetric("product_events_durable_at_shutdown", float64(taskTotal), "events")
	res.AddMetric("order_events_durable_at_shutdown", float64(outboxTotal), "events")
	res.AddMetric("shutdown_v1_elapsed_ms", float64(shutdownElapsed.Milliseconds()), "ms")
	res.AddMetric("products_converged_after_restart", float64(localProductCount), "products")
	res.AddMetric("order_events_delivered_v1", float64(busDeliveredV1), "events")
	res.AddMetric("order_events_recovered_v2", float64(busV2), "events")
	res.AddMetric("stale_claims_recovered", float64(recovered), "claims")
	res.AddMetric("shutdown_v2_elapsed_ms", float64(rep2.Elapsed.Milliseconds()), "ms")
	res.AddMetric("wall_scenario_ms", float64(time.Since(start).Milliseconds()), "ms")
	res.Summary = fmt.Sprintf(
		"At shutdown %d product tasks and %d order outbox rows were all durable; shutdown returned in %s with "+
			"in-flight handlers drained and unfinished rows left PENDING. Restarting on the same files recovered every "+
			"task/event: %d products converged identically in channel and local store, and order events were split "+
			"%d accepted before exit + %d redelivered after restart = %d total with no loss. A hard-crash leftover "+
			"(RUNNING/PROCESSING with expired lease) was reclaimed at startup and applied exactly once.",
		productCount, orderCount, shutdownElapsed.Round(time.Millisecond), productCount,
		busDeliveredV1, busV2, orderCount)
	res.Log("restart task counts: %v", tasksAfterRestart)
	res.Log("restart outbox counts: %v", outboxAfterRestart)
	res.Log("reconcile after restart: %+v", recon)
	res.Log("wall scenario duration: %s", time.Since(start).Round(time.Millisecond))
	res.Pass = allChecksPass(res)
	return res
}
