// Command orderverify is the repeatable local verification harness for the
// broker gateway's order convergence guarantees. It starts the real HTTP
// server (the same pkg/server wiring production uses) backed by an
// in-process simulated broker with configurable upstream latency, runs the
// acceptance scenarios from the task and prints an observable report:
//
//	go run ./cmd/orderverify                 # run all scenarios, exit nonzero on failure
//	go run ./cmd/orderverify -delay=20ms -concurrency=50 -samples=100
//	go run ./cmd/orderverify -serve         # run a live server for manual SIGTERM/curl checks
//
// The report shows the broker-side dispatch counters (the authoritative
// "how many times did the upstream receive the order" number), per-endpoint
// P50/P95/P99 latencies against the simulated 20ms upstream, the maximum
// overlap of serialized modify/cancel intervals, and the shutdown drain
// duration plus health/gate behavior.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/smallfish06/krsec/internal/orderlab"
	"github.com/smallfish06/krsec/pkg/broker"
	apiserver "github.com/smallfish06/krsec/pkg/server"
)

const verifyAccount = "verify-acc"

const (
	latencyP95Budget = 200 * time.Millisecond
	latencyP99Budget = 400 * time.Millisecond
	drainBudget      = 5 * time.Second
)

type report struct {
	mu       sync.Mutex
	passes   int
	failures []string
}

func (r *report) check(name string, ok bool, detail string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ok {
		r.passes++
		fmt.Printf("  [PASS] %s%s\n", name, detailSuffix(detail))
	} else {
		r.failures = append(r.failures, name)
		fmt.Printf("  [FAIL] %s%s\n", name, detailSuffix(detail))
	}
}

func detailSuffix(detail string) string {
	if detail == "" {
		return ""
	}
	return " — " + detail
}

func (r *report) summary() int {
	fmt.Printf("\n========================================\n")
	fmt.Printf("checks passed: %d, failed: %d\n", r.passes, len(r.failures))
	if len(r.failures) > 0 {
		fmt.Println("FAILED scenarios/checks:")
		for _, f := range r.failures {
			fmt.Printf("  - %s\n", f)
		}
		return 1
	}
	fmt.Println("ALL ORDER CONVERGENCE CHECKS PASSED")
	return 0
}

type httpResult struct {
	status int
	body   []byte
	d      time.Duration
}

func doRequest(client *http.Client, method, url, body string, headers map[string]string) httpResult {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		panic(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	start := time.Now()
	resp, err := client.Do(req)
	d := time.Since(start)
	if err != nil {
		return httpResult{status: 0, body: []byte(err.Error()), d: d}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return httpResult{status: resp.StatusCode, body: data, d: d}
}

type envelope struct {
	OK     bool                `json:"ok"`
	Error  string              `json:"error"`
	Broker string              `json:"broker"`
	Data   *broker.OrderResult `json:"data"`
}

func decodeEnvelope(b []byte) envelope {
	var e envelope
	_ = json.Unmarshal(b, &e)
	return e
}

func orderBody(clientOrderID string, qty int64, price float64) string {
	var b strings.Builder
	b.WriteString(`{"symbol":"005930","market":"KRX","side":"buy","type":"limit"`)
	if clientOrderID != "" {
		fmt.Fprintf(&b, `,"client_order_id":%q`, clientOrderID)
	}
	fmt.Fprintf(&b, `,"quantity":%d,"price":%v}`, qty, price)
	return b.String()
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func waitHealth(base string, want int, timeout time.Duration) bool {
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		res := doRequest(client, http.MethodGet, base+"/health", "", nil)
		if res.status == want {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

type harness struct {
	srv  *apiserver.Server
	up   *orderlab.Upstream
	base string
}

func newHarness(delay, opTimeout time.Duration) *harness {
	port := freePort()
	up := orderlab.New(delay)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := apiserver.New(apiserver.Options{
		Host:           "127.0.0.1",
		Port:           port,
		Accounts:       []apiserver.Account{{ID: verifyAccount, Name: "verify", Broker: "orderlab"}},
		Brokers:        map[string]broker.Broker{verifyAccount: up},
		OrderOpTimeout: opTimeout,
		Logger:         logger,
	})
	go func() { _ = srv.Run() }()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	if !waitHealth(base, http.StatusOK, 5*time.Second) {
		panic("verify server never became ready at " + base)
	}
	return &harness{srv: srv, up: up, base: base}
}

func (h *harness) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), drainBudget)
	defer cancel()
	_ = h.srv.Shutdown(ctx)
}

func measure(n, concurrency int, fn func(i int) httpResult) []time.Duration {
	if concurrency < 1 {
		concurrency = 1
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	latencies := make([]time.Duration, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			latencies[i] = fn(i).d
		}(i)
	}
	wg.Wait()
	return latencies
}

func printLatencyTable(r *report, name string, lat []time.Duration) {
	p50 := orderlab.Percentile(lat, 50)
	p95 := orderlab.Percentile(lat, 95)
	p99 := orderlab.Percentile(lat, 99)
	fmt.Printf("    %-28s n=%-4d p50=%6s p95=%6s p99=%6s (upstream delay 20ms; budgets p95<=%s p99<=%s)\n",
		name, len(lat), p50.Round(time.Microsecond), p95.Round(time.Microsecond), p99.Round(time.Microsecond),
		latencyP95Budget, latencyP99Budget)
	r.check(name+" P95 <= 200ms", p95 <= latencyP95Budget, "p95="+p95.Round(time.Microsecond).String())
	r.check(name+" P99 <= 400ms", p99 <= latencyP99Budget, "p99="+p99.Round(time.Microsecond).String())
}

// Scenario 1: 50 concurrent identical duplicate submissions -> one dispatch.
func scenarioDuplicates(r *report, concurrency int, delay time.Duration) {
	fmt.Println("\n[1] 50 concurrent duplicate submissions (same account + client_order_id + params)")
	h := newHarness(delay, 0)
	defer h.shutdown()
	client := &http.Client{Timeout: 10 * time.Second}
	key := fmt.Sprintf("dup-%d", time.Now().UnixNano())
	body := orderBody(key, 1, 70000)
	url := h.base + "/accounts/" + verifyAccount + "/orders"

	barrier := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]httpResult, concurrency)
	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func(i int) {
			defer wg.Done()
			<-barrier
			results[i] = doRequest(client, http.MethodPost, url, body, nil)
		}(i)
	}
	close(barrier)
	wg.Wait()

	all200 := true
	orderID := ""
	bodiesEqual := true
	var firstBody []byte
	lat := make([]time.Duration, concurrency)
	for i, res := range results {
		lat[i] = res.d
		if res.status != http.StatusOK {
			all200 = false
			fmt.Printf("    request %d status=%d body=%s\n", i, res.status, res.body)
			continue
		}
		env := decodeEnvelope(res.body)
		if env.Data == nil || env.Data.OrderID == "" {
			all200 = false
			continue
		}
		if orderID == "" {
			orderID = env.Data.OrderID
			firstBody = res.body
		} else if env.Data.OrderID != orderID || string(res.body) != string(firstBody) {
			bodiesEqual = false
		}
	}
	dispatch := h.up.PlaceCalls.Load()
	fmt.Printf("    broker PlaceOrder dispatch count = %d (want 1); committed orders = %d; identical responses = %v\n",
		dispatch, h.up.OrderCount(), bodiesEqual)
	r.check("all "+itoa(concurrency)+" duplicate responses are 200", all200, "")
	r.check("broker received exactly 1 dispatch", dispatch == 1, "PlaceCalls="+itoa(int(dispatch)))
	r.check("all duplicates return the identical first result", bodiesEqual && orderID != "", "order_id="+orderID)
	printLatencyTable(r, "duplicate POST (coalesced)", lat)
}

// Scenario 2: same key different params -> 409; original replays.
func scenarioMismatch(r *report, delay time.Duration) {
	fmt.Println("\n[2] Idempotency key reuse with different parameters")
	h := newHarness(delay, 0)
	defer h.shutdown()
	client := &http.Client{Timeout: 10 * time.Second}
	url := h.base + "/accounts/" + verifyAccount + "/orders"
	key := "mismatch-key"

	first := doRequest(client, http.MethodPost, url, orderBody(key, 1, 70000), nil)
	firstID := decodeEnvelope(first.body).Data.OrderID
	mismatch := doRequest(client, http.MethodPost, url, orderBody(key, 2, 71000), nil)
	replay := doRequest(client, http.MethodPost, url, orderBody(key, 1, 70000), nil)
	replayID := decodeEnvelope(replay.body).Data.OrderID

	fmt.Printf("    first=%d id=%s; mismatched=%d (%s); replay=%d id=%s; dispatch=%d\n",
		first.status, firstID, mismatch.status, decodeEnvelope(mismatch.body).Error, replay.status, replayID, h.up.PlaceCalls.Load())
	r.check("first submission succeeds", first.status == 200 && firstID != "", "")
	r.check("different parameters are explicitly rejected with 409", mismatch.status == http.StatusConflict, "status="+itoa(mismatch.status))
	r.check("original parameters replay the first result", replay.status == 200 && replayID == firstID, "")
	r.check("mismatch/replay caused no extra dispatch", h.up.PlaceCalls.Load() == 1, "PlaceCalls="+itoa(int(h.up.PlaceCalls.Load())))
}

// concurrentRequests fires n requests behind a barrier and returns their
// status codes in submission order.
func concurrentRequests(n int, fn func(i int) httpResult) []httpResult {
	barrier := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]httpResult, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			<-barrier
			results[i] = fn(i)
		}(i)
	}
	close(barrier)
	wg.Wait()
	return results
}

// Scenario 3: concurrent modify/cancel on one order serializes. First a burst
// of concurrent modifies must all reach the broker one after another; then a
// mixed modify/cancel race must stay overlap-free and converge consistently.
func scenarioSerialize(r *report, _ time.Duration) {
	fmt.Println("\n[3] Concurrent modify/cancel on the same order")
	h := newHarness(15*time.Millisecond, 0)
	defer h.shutdown()
	client := &http.Client{Timeout: 10 * time.Second}
	url := h.base + "/accounts/" + verifyAccount + "/orders"

	seed := doRequest(client, http.MethodPost, url, orderBody("serialize-seed", 10, 70000), nil)
	orderID := decodeEnvelope(seed.body).Data.OrderID
	opURL := url + "/" + orderID

	// Phase A: 10 concurrent modifies of the same pending order. Every request
	// must succeed and every modify must reach the broker exactly once, with
	// non-overlapping upstream intervals.
	const modBurst = 10
	modResults := concurrentRequests(modBurst, func(i int) httpResult {
		return doRequest(client, http.MethodPut, opURL, fmt.Sprintf(`{"price":%d}`, 70000+i*100), nil)
	})
	modOK := 0
	for _, res := range modResults {
		if res.status == http.StatusOK {
			modOK++
		}
	}
	modCallsAfterBurst := h.up.ModifyCalls.Load()
	overlapMods := orderlab.MaxOverlap(h.up.Events(), orderID)
	fmt.Printf("    phase A concurrent modifies: %d/%d 200; broker ModifyOrder calls=%d; max overlap=%d\n",
		modOK, modBurst, modCallsAfterBurst, overlapMods)
	r.check("all concurrent same-order modifies succeed", modOK == modBurst, fmt.Sprintf("%d/%d", modOK, modBurst))
	r.check("every modify reached the broker (serialized, none dropped)", modCallsAfterBurst == modBurst, "ModifyCalls="+itoa(int(modCallsAfterBurst)))
	r.check("modify intervals never overlap", overlapMods <= 1, "maxOverlap="+itoa(overlapMods))

	// Phase B: mixed modify/cancel race on the same order.
	const ops = 12
	results := concurrentRequests(ops, func(i int) httpResult {
		if i%2 == 0 {
			return doRequest(client, http.MethodPut, opURL, fmt.Sprintf(`{"price":%d}`, 72000+i*100), nil)
		}
		return doRequest(client, http.MethodDelete, opURL, "", nil)
	})
	statuses := make([]int, ops)
	conflicts := 0
	okStatus := true
	for i, res := range results {
		statuses[i] = res.status
		switch res.status {
		case http.StatusOK:
		case http.StatusConflict:
			conflicts++
		default:
			okStatus = false
		}
	}
	overlap := orderlab.MaxOverlap(h.up.Events(), orderID)
	final := doRequest(client, http.MethodGet, opURL, "", nil)
	finalStatus := decodeEnvelope(final.body).Data.Status
	brokerOrder, _ := h.up.Order(orderID)
	brokerStatus := brokerOrder.Result.Status
	fmt.Printf("    phase B mixed race: ops=%d (200=%d, 409 terminal=%d); broker total modify=%d cancel=%d; max overlap=%d\n",
		ops, ops-conflicts, conflicts, h.up.ModifyCalls.Load(), h.up.CancelCalls.Load(), overlap)
	fmt.Printf("    gateway final status=%s; broker final status=%s\n", finalStatus, brokerStatus)
	r.check("mixed race: every op got definite 200 or 409 (no cut/5xx)", okStatus, "")
	r.check("all same-order upstream intervals stay serialized (max overlap<=1)", overlap <= 1, "maxOverlap="+itoa(overlap))
	r.check("gateway final status matches broker", finalStatus == brokerStatus, "gateway="+string(finalStatus)+" broker="+string(brokerStatus))

	// A write after terminal convergence is refused locally without a broker call.
	if brokerStatus == broker.OrderStatusCancelled {
		modBefore := h.up.ModifyCalls.Load()
		late := doRequest(client, http.MethodPut, opURL, `{"price":71000}`, nil)
		r.check("modify after cancelled is refused 409 locally", late.status == http.StatusConflict, "status="+itoa(late.status))
		r.check("terminal guard did not call the broker", h.up.ModifyCalls.Load() == modBefore, "")
	}
}

// Scenario 4: upstream timeout after broker commit -> reconciliation + single dispatch on retry.
func scenarioTimeoutConvergence(r *report, _ time.Duration) {
	fmt.Println("\n[4] Upstream timeout with broker-side commit (lost response) + retry")
	h := newHarness(20*time.Millisecond, 150*time.Millisecond)
	defer h.shutdown()
	h.up.PlaceDelay = 400 * time.Millisecond
	h.up.SetPlaceMode(orderlab.ModeLostResponse)
	client := &http.Client{Timeout: 10 * time.Second}
	url := h.base + "/accounts/" + verifyAccount + "/orders"
	key := "lost-response-verify"
	body := orderBody(key, 1, 70000)

	first := doRequest(client, http.MethodPost, url, body, nil)
	firstID := ""
	if first.status == 200 && decodeEnvelope(first.body).Data != nil {
		firstID = decodeEnvelope(first.body).Data.OrderID
	}
	retry := doRequest(client, http.MethodPost, url, body, nil)
	retryID := decodeEnvelope(retry.body).Data.OrderID
	fmt.Printf("    first=%d id=%s (latency %s); retry=%d id=%s; PlaceCalls=%d; client-id lookups=%d\n",
		first.status, firstID, first.d.Round(time.Millisecond), retry.status, retryID, h.up.PlaceCalls.Load(), h.up.FindCalls.Load())
	r.check("ambiguous timeout converges to the reconciled order (200)", first.status == 200 && firstID != "", "status="+itoa(first.status)+" err="+decodeEnvelope(first.body).Error)
	r.check("retry returns the same reconciled result", retry.status == 200 && retryID == firstID, "")
	r.check("business submission dispatched to broker exactly once", h.up.PlaceCalls.Load() == 1, "PlaceCalls="+itoa(int(h.up.PlaceCalls.Load())))
	r.check("gateway performed a reconciliation lookup", h.up.FindCalls.Load() >= 1, "FindCalls="+itoa(int(h.up.FindCalls.Load())))
}

// Scenario 5: percentile latency across every order endpoint with 20ms upstream.
func scenarioLatencyBudget(r *report, samples int, delay time.Duration) {
	fmt.Printf("\n[5] Latency budget across order endpoints (upstream delay=%s, samples=%d, concurrency=20)\n", delay, samples)
	h := newHarness(delay, 0)
	defer h.shutdown()
	client := &http.Client{Timeout: 10 * time.Second}
	url := h.base + "/accounts/" + verifyAccount + "/orders"

	// Place samples with distinct keys; measure each client latency.
	placeIDs := make([]string, samples)
	placeLat := measure(samples, 20, func(i int) httpResult {
		key := fmt.Sprintf("lat-place-%d", i)
		res := doRequest(client, http.MethodPost, url, orderBody(key, int64(i%100+1), 70000+float64(i)), nil)
		if res.status == 200 {
			placeIDs[i] = decodeEnvelope(res.body).Data.OrderID
		}
		return res
	})
	printLatencyTable(r, "POST /orders (distinct keys)", placeLat)

	// GET status on the freshly placed distinct orders.
	getLat := measure(samples, 20, func(i int) httpResult {
		return doRequest(client, http.MethodGet, url+"/"+placeIDs[i], "", nil)
	})
	printLatencyTable(r, "GET /orders/{id}", getLat)

	// A dedicated pool for modify samples (each order modified once).
	modifyIDs := make([]string, samples)
	for i := 0; i < samples; i++ {
		res := doRequest(client, http.MethodPost, url, orderBody(fmt.Sprintf("lat-mod-seed-%d", i), 1, 70000), nil)
		modifyIDs[i] = decodeEnvelope(res.body).Data.OrderID
	}
	modLat := measure(samples, 20, func(i int) httpResult {
		return doRequest(client, http.MethodPut, url+"/"+modifyIDs[i], fmt.Sprintf(`{"price":%d}`, 70000+i), nil)
	})
	printLatencyTable(r, "PUT /orders/{id} (distinct orders)", modLat)

	// A dedicated pool for cancel samples.
	cancelIDs := make([]string, samples)
	for i := 0; i < samples; i++ {
		res := doRequest(client, http.MethodPost, url, orderBody(fmt.Sprintf("lat-cancel-seed-%d", i), 1, 70000), nil)
		cancelIDs[i] = decodeEnvelope(res.body).Data.OrderID
	}
	cancelLat := measure(samples, 20, func(i int) httpResult {
		return doRequest(client, http.MethodDelete, url+"/"+cancelIDs[i], "", nil)
	})
	printLatencyTable(r, "DELETE /orders/{id} (distinct orders)", cancelLat)
}

// Scenario 6: graceful shutdown drains an in-flight order, health goes 503
// draining -> unavailable, queries keep working, new mutations get explicit 503.
func scenarioShutdownDrain(r *report, delay time.Duration) {
	fmt.Println("\n[6] Graceful shutdown drain (in-flight place + health + queries + gate)")
	port := freePort()
	up := orderlab.New(delay)
	up.PlaceDelay = 300 * time.Millisecond
	started := make(chan struct{}, 1)
	up.OnPlaceStart = func() {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := apiserver.New(apiserver.Options{
		Host: "127.0.0.1", Port: port,
		Accounts: []apiserver.Account{{ID: verifyAccount, Name: "verify", Broker: "orderlab"}},
		Brokers:  map[string]broker.Broker{verifyAccount: up}, Logger: logger,
	})
	go func() { _ = srv.Run() }()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	if !waitHealth(base, http.StatusOK, 5*time.Second) {
		r.check("server ready before shutdown", false, "")
		return
	}
	seedID := up.SeedOrder(verifyAccount, "drain-query-seed", "005930", 1, 70000)
	client := &http.Client{Timeout: 10 * time.Second}

	postCh := make(chan httpResult, 1)
	go func() {
		postCh <- doRequest(client, http.MethodPost, base+"/accounts/"+verifyAccount+"/orders",
			orderBody("shutdown-place", 1, 70000), nil)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		r.check("in-flight place reached upstream", false, "")
		return
	}

	shutdownDone := make(chan time.Duration, 1)
	drainStart := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), drainBudget)
		defer cancel()
		_ = srv.Shutdown(ctx)
		shutdownDone <- time.Since(drainStart)
	}()

	// Health must report 503 draining while the slow place is in flight.
	draining := waitHealth(base, http.StatusServiceUnavailable, 2*time.Second)
	healthDuring := doRequest(client, http.MethodGet, base+"/health", "", nil)
	healthDrainingBody := string(healthDuring.body)

	// Query during drain still returns 200.
	queryDuring := doRequest(client, http.MethodGet, base+"/accounts/"+verifyAccount+"/orders/"+seedID, "", nil)

	var post httpResult
	select {
	case post = <-postCh:
	case <-time.After(6 * time.Second):
		r.check("in-flight place answered", false, "timeout waiting for response")
		return
	}
	var drainDur time.Duration
	select {
	case drainDur = <-shutdownDone:
	case <-time.After(6 * time.Second):
		r.check("Shutdown returned", false, "timeout")
		return
	}

	fmt.Printf("    drain duration=%s (budget %s); in-flight POST status=%d id=%s\n",
		drainDur.Round(time.Millisecond), drainBudget, post.status, decodeEnvelope(post.body).Data.OrderID)
	fmt.Printf("    health during drain: status=%d body=%s; query during drain status=%d\n",
		healthDuring.status, strings.TrimSpace(healthDrainingBody), queryDuring.status)

	r.check("drain finished within 5s", drainDur <= drainBudget, "drain="+drainDur.Round(time.Millisecond).String())
	r.check("in-flight order request got 200 (no connection cut)", post.status == 200 && decodeEnvelope(post.body).Data != nil, "status="+itoa(post.status))
	r.check("health returned 503 while draining", draining && healthDuring.status == 503, "status="+itoa(healthDuring.status))
	r.check("health body reports draining", strings.Contains(healthDrainingBody, `"draining"`), "")
	r.check("query during drain returned 200", queryDuring.status == 200, "status="+itoa(queryDuring.status))

	// After shutdown the in-process mux reports unavailable and rejects new mutations.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	srv.App().Mux.ServeHTTP(rr, req)
	healthAfter := rr.Body.String()
	r.check("health after drain is 503 unavailable", rr.Code == 503 && strings.Contains(healthAfter, `"unavailable"`), "code="+itoa(rr.Code))

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/accounts/"+verifyAccount+"/orders",
		strings.NewReader(orderBody("after-shutdown", 1, 70000)))
	req.Header.Set("Content-Type", "application/json")
	srv.App().Mux.ServeHTTP(rr, req)
	r.check("new order after shutdown gets explicit 503", rr.Code == 503 && strings.Contains(rr.Body.String(), "shutting down"), "code="+itoa(rr.Code))
	r.check("post-shutdown order never reached broker", up.PlaceCalls.Load() == 1, "PlaceCalls="+itoa(int(up.PlaceCalls.Load())))
}

// Scenario 7: a stuck upstream is explicitly failed (504) inside the drain budget.
func scenarioStuckShutdown(r *report) {
	fmt.Println("\n[7] Stuck upstream during shutdown -> explicit failure within budget")
	port := freePort()
	up := orderlab.New(20 * time.Millisecond)
	up.SetPlaceMode(orderlab.ModeStall)
	up.PlaceDelay = 30 * time.Second
	started := make(chan struct{}, 1)
	up.OnPlaceStart = func() {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := apiserver.New(apiserver.Options{
		Host: "127.0.0.1", Port: port,
		Accounts:       []apiserver.Account{{ID: verifyAccount, Name: "verify", Broker: "orderlab"}},
		Brokers:        map[string]broker.Broker{verifyAccount: up},
		OrderOpTimeout: 300 * time.Millisecond,
		Logger:         logger,
	})
	go func() { _ = srv.Run() }()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	if !waitHealth(base, http.StatusOK, 5*time.Second) {
		r.check("server ready", false, "")
		return
	}
	client := &http.Client{Timeout: 10 * time.Second}
	postCh := make(chan httpResult, 1)
	go func() {
		postCh <- doRequest(client, http.MethodPost, base+"/accounts/"+verifyAccount+"/orders",
			orderBody("stall-place", 1, 70000), nil)
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		r.check("stalled place started", false, "")
		return
	}

	drainDone := make(chan time.Duration, 1)
	start := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), drainBudget)
		defer cancel()
		_ = srv.Shutdown(ctx)
		drainDone <- time.Since(start)
	}()

	var post httpResult
	select {
	case post = <-postCh:
	case <-time.After(3 * time.Second):
		r.check("stuck request explicitly answered", false, "no response")
		return
	}
	var drainDur time.Duration
	select {
	case drainDur = <-drainDone:
	case <-time.After(6 * time.Second):
		r.check("shutdown returned", false, "timeout")
		return
	}
	fmt.Printf("    stuck POST status=%d body=%s; drain duration=%s\n", post.status, strings.TrimSpace(string(post.body)), drainDur.Round(time.Millisecond))
	r.check("stuck operation returns explicit 504 (not a cut)", post.status == http.StatusGatewayTimeout, "status="+itoa(post.status)+" body="+string(post.body))
	r.check("stuck-scenario drain within 5s", drainDur <= drainBudget, "drain="+drainDur.Round(time.Millisecond).String())
}

// serveMode runs a live verification server backed by the lab upstream so a
// human can exercise it with curl and send SIGTERM to observe real drain.
func serveMode(addr string, delay time.Duration) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid -addr %q: %v\n", addr, err)
		os.Exit(2)
	}
	port := 0
	fmt.Sscan(portStr, &port)
	up := orderlab.New(delay)
	srv := apiserver.New(apiserver.Options{
		Host:     host,
		Port:     port,
		Accounts: []apiserver.Account{{ID: verifyAccount, Name: "orderlab", Broker: "orderlab"}},
		Brokers:  map[string]broker.Broker{verifyAccount: up},
	})
	fmt.Printf("orderverify live server on http://%s (upstream delay=%s)\n", addr, delay)
	fmt.Printf("  health:        curl -i http://%s/health\n", addr)
	fmt.Printf("  place (repeat 50x with same client_order_id):\n")
	fmt.Printf("    curl -s -X POST http://%s/accounts/%s/orders -H 'Content-Type: application/json' \\\n", addr, verifyAccount)
	fmt.Printf("      -d '{\"client_order_id\":\"demo-1\",\"symbol\":\"005930\",\"market\":\"KRX\",\"side\":\"buy\",\"type\":\"limit\",\"quantity\":1,\"price\":70000}'\n")
	fmt.Printf("  serialize:    curl -X PUT  http://%s/accounts/%s/orders/LAB-000001 -H 'Content-Type: application/json' -d '{\"price\":71000}'\n", addr, verifyAccount)
	fmt.Printf("  cancel:       curl -X DELETE http://%s/accounts/%s/orders/LAB-000001\n", addr, verifyAccount)
	fmt.Printf("  query:        curl -s http://%s/accounts/%s/orders/LAB-000001\n", addr, verifyAccount)
	fmt.Printf("  stop:         send SIGTERM (Ctrl-C) and watch the drain logs; counters print on exit\n")
	if err := srv.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "server error: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("\nshutdown finished. Broker-side counters: PlaceOrder=%d ModifyOrder=%d CancelOrder=%d GetOrder=%d FindByClient=%d\n",
		up.PlaceCalls.Load(), up.ModifyCalls.Load(), up.CancelCalls.Load(), up.GetCalls.Load(), up.FindCalls.Load())
}

func itoa(v int) string {
	return fmt.Sprintf("%d", v)
}

func main() {
	delay := flag.Duration("delay", 20*time.Millisecond, "simulated upstream latency for order operations")
	concurrency := flag.Int("concurrency", 50, "concurrent duplicate submissions in scenario 1")
	samples := flag.Int("samples", 100, "samples per endpoint in the latency budget scenario")
	serve := flag.Bool("serve", false, "run a live verification server instead of the automated report")
	addr := flag.String("addr", "127.0.0.1:18099", "listen address for -serve mode")
	flag.Parse()

	if *serve {
		serveMode(*addr, *delay)
		return
	}

	// Keep the automated report readable: silence fuego's per-request slog
	// middleware and the default slog handler before constructing servers.
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))

	r := &report{}
	fmt.Println("krsec order-convergence verification")
	fmt.Printf("upstream delay=%s duplicate concurrency=%d latency samples/endpoint=%d budgets: p95<=%s p99<=%s drain<=%s\n",
		*delay, *concurrency, *samples, latencyP95Budget, latencyP99Budget, drainBudget)

	scenarioDuplicates(r, *concurrency, *delay)
	scenarioMismatch(r, *delay)
	scenarioSerialize(r, *delay)
	scenarioTimeoutConvergence(r, *delay)
	scenarioLatencyBudget(r, *samples, *delay)
	scenarioShutdownDrain(r, *delay)
	scenarioStuckShutdown(r)

	os.Exit(r.summary())
}
