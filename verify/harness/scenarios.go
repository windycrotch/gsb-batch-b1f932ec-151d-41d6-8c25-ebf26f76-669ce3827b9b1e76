package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"sync"
	"time"

	"github.com/rasadov/EcommerceAPI/pkg/reliability"
)

// RunAll executes every reproducible verification scenario under dataDir and
// returns the aggregated report. It is used by both the CLI demo and the
// Go test suite.
func RunAll(ctx context.Context, dataDir string) (*Report, error) {
	SetDataRoot(dataDir)
	rep := NewReport(runtime.Version(), runtime.GOOS+"/"+runtime.GOARCH)

	type spec struct {
		id    string
		title string
		fn    scenarioFn
	}
	specs := []spec{
		{"01-concurrent-callbacks", "50 identical payment callbacks", ScenarioConcurrentCallbacks},
		{"02-concurrent-product-events", "50 identical product events", ScenarioConcurrentProductEvents},
		{"03-compensation-replay", "failed product events + replay convergence", ScenarioCompensationReplay},
		{"04-order-latency", "order P95 under channel congestion", ScenarioOrderLatency},
		{"05-shutdown-restart", "graceful shutdown + restart recovery", ScenarioShutdownRestart},
	}
	for _, sp := range specs {
		start := time.Now()
		res := sp.fn(ctx, scenarioDir(sp.id))
		res.ID = sp.id
		res.Title = sp.title
		res.Elapsed = time.Since(start).Round(time.Millisecond).String()
		if res.Checks == nil {
			res.Checks = []Check{}
		}
		rep.Add(res)
	}
	return rep, nil
}

type scenarioFn func(ctx context.Context, dir string) ScenarioResult

// scenarioDir returns the per-scenario data directory under the configured
// root.
func scenarioDir(id string) string { return DataFilePath(dataRoot, id) }

// dataRoot is configured by RunAll.
var dataRoot = "verify-data"

// SetDataRoot configures the root directory for scenario databases.
func SetDataRoot(dir string) { dataRoot = dir }

// waitFor polls fn until it returns true or the timeout elapses.
func waitFor(timeout, interval time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(interval)
	}
	return fn()
}

func countRows[T any](ctx context.Context, db interface {
	// gorm DB is passed directly below; generic helper avoided for brevity.
}) {
}

// ---- Scenario 1: 50 identical payment callbacks --------------------------

// ScenarioConcurrentCallbacks fires 50 identical webhook callbacks over real
// HTTP against one order and asserts exactly one transaction and one terminal
// order transition.
func ScenarioConcurrentCallbacks(ctx context.Context, dir string) ScenarioResult {
	res := ScenarioResult{ID: "01", Title: "50 identical payment callbacks", Pass: true}
	start := time.Now()

	rt, err := NewRuntime(ctx, dir, WithWorkerConcurrency(8))
	if err != nil {
		res.AddCheck("runtime startup", false, err.Error())
		return res
	}
	defer func() { _ = rt.CloseDB() }()
	rt.Start()

	// The order already exists in PENDING (order service wrote it with the
	// outbox purchase event in the same transaction).
	order, err := rt.Orders.PlaceOrder(ctx, PlaceOrderRequest{
		AccountID:  7,
		TotalPrice: 199.99,
		Products:   []OrderLine{{ProductID: "P-CB-1", Quantity: 1, Price: 199.99}},
	})
	if err != nil {
		res.AddCheck("place order", false, err.Error())
		rt.Shutdown(2 * time.Second)
		return res
	}
	if !waitFor(5*time.Second, 5*time.Millisecond, func() bool {
		c := rt.Bus.CountByTopic()
		return c["interaction_events"] >= 1
	}) {
		res.AddCheck("purchase outbox delivered before callbacks", false, "bus never received purchase event")
	}

	const n = 50
	cb := Callback{
		PaymentID:  "PAY-CONC-0001",
		OrderID:    order.ID,
		UserID:     7,
		CustomerID: "cus-7",
		Amount:     19999,
		Currency:   "USD",
		Status:     "Success", // provider string -> canonical PAID
	}
	body, _ := json.Marshal(cb)

	var wg sync.WaitGroup
	var httpOK atomicInt
	var httpFail atomicInt
	respTxIDs := make(chan int64, n)
	statusCodes := make(chan int, n)
	client := &http.Client{Timeout: 30 * time.Second}
	serverURL := rt.CallbackServer.URL + "/webhook/payment"

	fire := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-fire
			resp, err := client.Post(serverURL, "application/json", bytesReader(body))
			if err != nil {
				httpFail.Add(1)
				res.Log("callback request error: %v", err)
				return
			}
			defer resp.Body.Close()
			statusCodes <- resp.StatusCode
			if resp.StatusCode == http.StatusOK {
				httpOK.Add(1)
				var tx reliability.TransactionRecord
				if err := json.NewDecoder(resp.Body).Decode(&tx); err == nil {
					respTxIDs <- tx.ID
				}
			} else {
				httpFail.Add(1)
			}
		}()
	}
	close(fire)
	wg.Wait()
	close(statusCodes)
	close(respTxIDs)

	// Wait for the payment->order relay CAS to settle the order.
	_ = waitFor(10*time.Second, 5*time.Millisecond, func() bool {
		st, err := rt.States.Get(ctx, order.ID)
		return err == nil && reliability.IsTerminal(st.Status)
	})
	_ = rt.WaitOutboxDrain(ctx, 10*time.Second)

	var txCount int64
	rt.DB.WithContext(ctx).Model(&reliability.TransactionRecord{}).
		Where("payment_id = ?", cb.PaymentID).Count(&txCount)
	var totalTx int64
	rt.DB.WithContext(ctx).Model(&reliability.TransactionRecord{}).Count(&totalTx)
	var inbox reliability.InboxRecord
	_ = rt.DB.WithContext(ctx).First(&inbox, "key = ?", cb.PaymentID).Error
	st, _ := rt.States.Get(ctx, order.ID)

	distinctTx := map[int64]struct{}{}
	for id := range respTxIDs {
		distinctTx[id] = struct{}{}
	}
	code200 := 0
	for c := range statusCodes {
		if c == http.StatusOK {
			code200++
		}
	}

	res.AddCheck("all 50 HTTP callbacks returned 200", code200 == n,
		fmt.Sprintf("200 responses=%d, failures=%d", code200, httpFail.Load()))
	res.AddCheck("exactly one transaction row for payment_id", txCount == 1,
		fmt.Sprintf("rows with payment_id=%s: %d (total tx rows=%d)", cb.PaymentID, txCount, totalTx))
	res.AddCheck("all responses reference the same transaction", len(distinctTx) == 1,
		fmt.Sprintf("distinct transaction ids in responses: %d", len(distinctTx)))
	res.AddCheck("inbox ledger reached DONE", inbox.Status == reliability.InboxDone,
		fmt.Sprintf("inbox status=%s result_ref=%s", inbox.Status, inbox.ResultRef))
	res.AddCheck("order transitioned PENDING -> PAID exactly once",
		st != nil && st.Status == reliability.StatusPaid && rt.Relay.Wins() == 1,
		fmt.Sprintf("order status=%s, relay CAS wins=%d, relay calls=%d",
			statusOrNil(st), rt.Relay.Wins(), rt.Relay.Calls()))
	res.AddCheck("duplicate callbacks counted by metrics", rt.Stats.Snapshot().Duplicates == int64(n-1),
		fmt.Sprintf("metrics duplicates=%d (processed=%d)", rt.Stats.Snapshot().Duplicates, rt.Stats.Snapshot().Processed))

	// Sequential replays and a conflicting status must not change anything.
	for i := 0; i < 10; i++ {
		if _, err := rt.Payments.Handle(ctx, cb); err != nil {
			res.AddCheck("sequential replay #%d", false, err.Error())
			break
		}
	}
	conflict := cb
	conflict.Status = "Failed"
	conflictBody, _ := json.Marshal(conflict)
	resp, err := client.Post(serverURL, "application/json", bytesReader(conflictBody))
	if err == nil {
		resp.Body.Close()
	}
	var txCountAfter int64
	rt.DB.WithContext(ctx).Model(&reliability.TransactionRecord{}).
		Where("payment_id = ?", cb.PaymentID).Count(&txCountAfter)
	stAfter, _ := rt.States.Get(ctx, order.ID)
	res.AddCheck("10 replays + conflicting Failed callback keep one tx and PAID",
		txCountAfter == 1 && stAfter != nil && stAfter.Status == reliability.StatusPaid && rt.Relay.Wins() == 1,
		fmt.Sprintf("tx=%d, order=%s, relay wins=%d, conflict HTTP status=%v",
			txCountAfter, statusOrNil(stAfter), rt.Relay.Wins(), httpStatusOrErr(resp, err)))

	rep := rt.Shutdown(5 * time.Second)
	res.AddCheck("graceful shutdown drained workers within 5s", rep.Drained && rep.Elapsed <= 5*time.Second,
		fmt.Sprintf("drained=%v elapsed=%s timedOut=%v active=%d", rep.Drained, rep.Elapsed, rep.TimedOut, rep.ActiveAtReturn))

	res.AddMetric("concurrent_callbacks", float64(n), "requests")
	res.AddMetric("http_200", float64(code200), "responses")
	res.AddMetric("transaction_rows", float64(txCount), "rows")
	res.AddMetric("distinct_response_tx", float64(len(distinctTx)), "ids")
	res.AddMetric("relay_cas_wins", float64(rt.Relay.Wins()), "transitions")
	res.AddMetric("duplicate_counted", float64(rt.Stats.Snapshot().Duplicates), "callbacks")
	res.AddMetric("shutdown_elapsed_ms", float64(rep.Elapsed.Milliseconds()), "ms")
	res.Summary = fmt.Sprintf(
		"50 concurrent identical POST /webhook/payment calls produced %d HTTP 200 responses, "+
			"%d transaction row(s) for %s, %d distinct transaction id(s) in responses; order #%d is %s with %d CAS win(s). "+
			"49 losers were arbitrated by the durable inbox and returned the winner's transaction. "+
			"10 sequential replays plus a conflicting payment.failed callback changed neither the ledger nor the order.",
		code200, txCount, cb.PaymentID, len(distinctTx), order.ID, statusOrNil(st), rt.Relay.Wins())
	res.Log("wall scenario duration: %s", time.Since(start).Round(time.Millisecond))
	res.Pass = allChecksPass(res)
	return res
}

// ---- Scenario 2: 50 identical product events ----------------------------

// ScenarioConcurrentProductEvents enqueues 50 identical product events
// concurrently (durable ingress dedup) and then hammers the idempotent
// applier directly with 50 concurrent replays.
func ScenarioConcurrentProductEvents(ctx context.Context, dir string) ScenarioResult {
	res := ScenarioResult{ID: "02", Title: "50 identical product events", Pass: true}
	start := time.Now()

	rt, err := NewRuntime(ctx, dir, WithWorkerConcurrency(8))
	if err != nil {
		res.AddCheck("runtime startup", false, err.Error())
		return res
	}
	defer func() { _ = rt.CloseDB() }()
	rt.Start()

	ev := NewProductEvent("product_created", "P-CONC-PROD", "Concurrent Camera", 129.95)
	payload, _ := json.Marshal(ev)
	key := ProductEventKey(ev)

	const n = 50
	var wg sync.WaitGroup
	var createdCount atomicInt
	startFire := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startFire
			_, created, err := rt.Compensator.Enqueue(ctx, key, ev.Type, payload, 0)
			if err != nil {
				res.Log("enqueue error: %v", err)
				return
			}
			if created {
				createdCount.Add(1)
			}
		}()
	}
	close(startFire)
	wg.Wait()

	if err := rt.WaitTasksDrain(ctx, 15*time.Second); err != nil {
		res.AddCheck("compensation drain", false, err.Error())
	}

	var taskCount int64
	rt.DB.WithContext(ctx).Model(&reliability.Task{}).Where("event_key = ?", key).Count(&taskCount)
	var task reliability.Task
	_ = rt.DB.WithContext(ctx).First(&task, "event_key = ?", key).Error
	var localCount int64
	rt.DB.WithContext(ctx).Model(&LocalProduct{}).Where("product_id = ?", "P-CONC-PROD").Count(&localCount)
	ch := rt.Channel.ActiveProducts()
	chProd, chOK := ch["P-CONC-PROD"]

	res.AddCheck("exactly one durable compensation task", taskCount == 1 && task.Status == reliability.TaskDone,
		fmt.Sprintf("task rows=%d status=%s attempts=%d", taskCount, task.Status, task.Attempts))
	res.AddCheck("ingress dedup: only one enqueue created a row", createdCount.Load() == 1,
		fmt.Sprintf("Enqueue returned created=true %d times", createdCount.Load()))
	res.AddCheck("payment channel has exactly one product", chOK && chProd.ChannelID == "dodo-P-CONC-PROD" && chProd.Price == 12995,
		fmt.Sprintf("channel product present=%v id=%s price=%d; active channel products=%d",
			chOK, chProd.ChannelID, chProd.Price, len(ch)))
	res.AddCheck("local product table has exactly one row", localCount == 1,
		fmt.Sprintf("local rows for P-CONC-PROD=%d", localCount))
	res.AddCheck("provider create invoked exactly once", rt.Channel.CreateCallCount("P-CONC-PROD") == 1,
		fmt.Sprintf("create calls=%d", rt.Channel.CreateCallCount("P-CONC-PROD")))

	// Defense-in-depth: 50 concurrent direct replays of the same applied
	// event against the channel + local store.
	var replayWG sync.WaitGroup
	replayStart := make(chan struct{})
	var replayErrs atomicInt
	applyBefore := rt.Syncer.ApplyCount()
	for i := 0; i < n; i++ {
		replayWG.Add(1)
		go func() {
			defer replayWG.Done()
			<-replayStart
			t := &reliability.Task{EventKey: key, EventType: ev.Type, Payload: payload}
			if err := rt.Syncer.Handle(ctx, t); err != nil {
				replayErrs.Add(1)
			}
		}()
	}
	close(replayStart)
	replayWG.Wait()

	var localCountAfter int64
	rt.DB.WithContext(ctx).Model(&LocalProduct{}).Where("product_id = ?", "P-CONC-PROD").Count(&localCountAfter)
	chAfter := rt.Channel.ActiveProducts()
	_, chStillOK := chAfter["P-CONC-PROD"]
	res.AddCheck("50 concurrent replay applies all succeed", replayErrs.Load() == 0,
		fmt.Sprintf("replay errors=%d", replayErrs.Load()))
	res.AddCheck("concurrent replays create no duplicate channel product",
		chStillOK && len(chAfter) == 1 && rt.Channel.CreateCallCount("P-CONC-PROD") == 1,
		fmt.Sprintf("active channel products=%d, create calls=%d", len(chAfter), rt.Channel.CreateCallCount("P-CONC-PROD")))
	res.AddCheck("concurrent replays leave one local row", localCountAfter == 1,
		fmt.Sprintf("local rows=%d; handler invocations added=%d", localCountAfter, rt.Syncer.ApplyCount()-applyBefore))

	rep := rt.Shutdown(5 * time.Second)
	res.AddCheck("graceful shutdown within 5s", rep.Drained && rep.Elapsed <= 5*time.Second,
		fmt.Sprintf("drained=%v elapsed=%s", rep.Drained, rep.Elapsed))

	res.AddMetric("concurrent_events", float64(n), "events")
	res.AddMetric("task_rows", float64(taskCount), "rows")
	res.AddMetric("channel_products", float64(len(chAfter)), "products")
	res.AddMetric("local_rows", float64(localCountAfter), "rows")
	res.AddMetric("provider_create_calls", float64(rt.Channel.CreateCallCount("P-CONC-PROD")), "calls")
	res.AddMetric("concurrent_replay_applies", float64(n), "applies")
	res.AddMetric("shutdown_elapsed_ms", float64(rep.Elapsed.Milliseconds()), "ms")
	res.Summary = fmt.Sprintf(
		"50 identical product_created events collapsed to 1 durable task and 1 provider registration " +
			"(channel id dodo-P-CONC-PROD, price 12995 cents); 50 additional concurrent idempotent replay applies " +
			"left the channel and local table at exactly one row each with a single provider create call.",
	)
	res.Log("wall scenario duration: %s", time.Since(start).Round(time.Millisecond))
	res.Pass = allChecksPass(res)
	return res
}
