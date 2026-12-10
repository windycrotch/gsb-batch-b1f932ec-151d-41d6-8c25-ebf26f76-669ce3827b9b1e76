package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/smallfish06/krsec/internal/orderlab"
	"github.com/smallfish06/krsec/pkg/broker"
	"github.com/smallfish06/krsec/pkg/config"
)

const labAccount = "lab-acc"

var labHTTPClient = &http.Client{Timeout: 15 * time.Second}

func newLabServer(t *testing.T, up *orderlab.Upstream, opts ...func(*ServerOptions)) *Server {
	t.Helper()
	cfg := &config.Config{
		Server:   config.ServerConfig{Host: "127.0.0.1", Port: 0},
		Accounts: []config.AccountConfig{{AccountID: labAccount}},
	}
	so := ServerOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, fn := range opts {
		fn(&so)
	}
	s := newBaseServerWithOptions(cfg, so)
	s.brokers[labAccount] = up
	s.accounts = cfg.Accounts
	t.Cleanup(s.Close)
	return s
}

func newLabHTTPServer(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(s.router.Mux)
	t.Cleanup(ts.Close)
	return ts
}

type labEnvelope struct {
	OK     bool                `json:"ok"`
	Error  string              `json:"error"`
	Broker string              `json:"broker"`
	Data   *broker.OrderResult `json:"data"`
}

func labPostBody(clientOrderID string, qty int64, price float64) string {
	var sb strings.Builder
	sb.WriteString(`{"symbol":"005930","market":"KRX","side":"buy","type":"limit"`)
	if clientOrderID != "" {
		fmt.Fprintf(&sb, `,"client_order_id":%q`, clientOrderID)
	}
	fmt.Fprintf(&sb, `,"quantity":%d,"price":%v}`, qty, price)
	return sb.String()
}

func labDo(t *testing.T, client *http.Client, method, url, body string, headers map[string]string) (int, []byte, time.Duration) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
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
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, data, d
}

func decodeLabEnvelope(t *testing.T, data []byte) labEnvelope {
	t.Helper()
	var env labEnvelope
	if err := json.Unmarshal(data, &env); err != nil {
		t.Fatalf("decode envelope %q: %v", string(data), err)
	}
	return env
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func waitHealthStatus(t *testing.T, base string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := labHTTPClient.Get(base + "/health")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == want {
				return
			}
		} else {
			lastErr = err
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("health never reached status %d (last error: %v)", want, lastErr)
}

// The headline budget scenario: 50 concurrent identical submissions with the
// same client order id must reach the broker exactly once and every caller
// receives the same first result.
func TestOrderConvergence_50DuplicateSubmissionsDispatchOnce(t *testing.T) {
	up := orderlab.New(20 * time.Millisecond)
	s := newLabServer(t, up)
	ts := newLabHTTPServer(t, s)

	const n = 50
	const key = "dup-50-0001"
	body := labPostBody(key, 1, 70000)

	var (
		wg        sync.WaitGroup
		barrier   = make(chan struct{})
		mu        sync.Mutex
		statuses  = make([]int, n)
		bodies    = make([][]byte, n)
		latencies = make([]time.Duration, n)
	)
	wg.Add(n)
	startAll := time.Now()
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			<-barrier
			status, data, d := labDo(t, labHTTPClient, http.MethodPost, ts.URL+"/accounts/"+labAccount+"/orders", body, nil)
			mu.Lock()
			statuses[i] = status
			bodies[i] = data
			latencies[i] = d
			mu.Unlock()
		}(i)
	}
	close(barrier)
	wg.Wait()
	wall := time.Since(startAll)

	for i, st := range statuses {
		if st != http.StatusOK {
			t.Fatalf("request %d status = %d, body=%s", i, st, bodies[i])
		}
	}
	if up.PlaceCalls.Load() != 1 {
		t.Fatalf("broker PlaceOrder calls = %d, want exactly 1", up.PlaceCalls.Load())
	}
	if up.OrderCount() != 1 {
		t.Fatalf("committed orders = %d, want 1", up.OrderCount())
	}

	first := decodeLabEnvelope(t, bodies[0])
	if !first.OK || first.Data == nil || first.Data.OrderID == "" {
		t.Fatalf("first response missing order: %s", string(bodies[0]))
	}
	wantOrderID := first.Data.OrderID
	for i := 1; i < n; i++ {
		env := decodeLabEnvelope(t, bodies[i])
		if env.Data == nil || env.Data.OrderID != wantOrderID {
			t.Fatalf("request %d order_id = %v, want %s", i, env.Data, wantOrderID)
		}
		if !bytes.Equal(bodies[i], bodies[0]) {
			t.Fatalf("response %d differs from first response:\nfirst: %s\nother: %s", i, bodies[0], bodies[i])
		}
	}

	p95 := orderlab.Percentile(latencies, 95)
	p99 := orderlab.Percentile(latencies, 99)
	t.Logf("50 duplicates: dispatch=%d wall=%s p50=%s p95=%s p99=%s",
		up.PlaceCalls.Load(), wall, orderlab.Percentile(latencies, 50), p95, p99)
	if p95 > 200*time.Millisecond {
		t.Errorf("p95 = %s exceeds 200ms budget (upstream 20ms)", p95)
	}
	if p99 > 400*time.Millisecond {
		t.Errorf("p99 = %s exceeds 400ms budget (upstream 20ms)", p99)
	}
}

// Same key with different parameters is rejected explicitly; the original
// parameters still replay the first result without a second dispatch.
func TestOrderIdempotency_ParameterMismatchRejectedAndOriginalReplayed(t *testing.T) {
	up := orderlab.New(5 * time.Millisecond)
	s := newLabServer(t, up)
	ts := newLabHTTPServer(t, s)
	url := ts.URL + "/accounts/" + labAccount + "/orders"

	st, data, _ := labDo(t, labHTTPClient, http.MethodPost, url, labPostBody("key-mismatch", 1, 70000), nil)
	if st != http.StatusOK {
		t.Fatalf("first place status=%d body=%s", st, data)
	}
	first := decodeLabEnvelope(t, data)
	wantID := first.Data.OrderID

	// Same key, different quantity/price -> 409 and no new dispatch.
	st, data, _ = labDo(t, labHTTPClient, http.MethodPost, url, labPostBody("key-mismatch", 2, 71000), nil)
	if st != http.StatusConflict {
		t.Fatalf("mismatched params status=%d, want 409 body=%s", st, data)
	}
	if !strings.Contains(string(data), "different order parameters") {
		t.Fatalf("mismatch error not explicit: %s", data)
	}
	if up.PlaceCalls.Load() != 1 {
		t.Fatalf("dispatch after mismatch = %d, want 1", up.PlaceCalls.Load())
	}

	// Identical retry -> cached first result, still one dispatch.
	st, data, _ = labDo(t, labHTTPClient, http.MethodPost, url, labPostBody("key-mismatch", 1, 70000), nil)
	if st != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", st, data)
	}
	if env := decodeLabEnvelope(t, data); env.Data.OrderID != wantID {
		t.Fatalf("retry order_id=%s want %s", env.Data.OrderID, wantID)
	}
	if up.PlaceCalls.Load() != 1 {
		t.Fatalf("dispatch after replay = %d, want 1", up.PlaceCalls.Load())
	}

	// Idempotency-Key header works as the key when the body omits the field.
	hdr := map[string]string{"Idempotency-Key": "header-key-1"}
	bodyNoClient := `{"symbol":"005930","market":"KRX","side":"sell","type":"limit","quantity":3,"price":69000}`
	st, data, _ = labDo(t, labHTTPClient, http.MethodPost, url, bodyNoClient, hdr)
	if st != http.StatusOK {
		t.Fatalf("header-key first status=%d body=%s", st, data)
	}
	hdrID := decodeLabEnvelope(t, data).Data.OrderID
	st, data, _ = labDo(t, labHTTPClient, http.MethodPost, url, bodyNoClient, hdr)
	if st != http.StatusOK || decodeLabEnvelope(t, data).Data.OrderID != hdrID {
		t.Fatalf("header-key replay failed: status=%d body=%s", st, data)
	}
	st, data, _ = labDo(t, labHTTPClient, http.MethodPost, url,
		`{"symbol":"005930","market":"KRX","side":"sell","type":"limit","quantity":4,"price":69000}`, hdr)
	if st != http.StatusConflict {
		t.Fatalf("header-key mismatch status=%d want 409 body=%s", st, data)
	}
	if up.PlaceCalls.Load() != 2 {
		t.Fatalf("total dispatch = %d, want 2 (one per distinct key)", up.PlaceCalls.Load())
	}
}

// The idempotency scope is the account: the same client order id on two
// accounts is two independent submissions.
func TestOrderIdempotency_ScopedPerAccount(t *testing.T) {
	up := orderlab.New(2 * time.Millisecond)
	cfg := &config.Config{
		Server:   config.ServerConfig{Host: "127.0.0.1", Port: 0},
		Accounts: []config.AccountConfig{{AccountID: "acc-a"}, {AccountID: "acc-b"}},
	}
	s := newBaseServerWithOptions(cfg, ServerOptions{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	s.brokers["acc-a"] = up
	s.brokers["acc-b"] = up
	s.accounts = cfg.Accounts
	t.Cleanup(s.Close)
	ts := newLabHTTPServer(t, s)

	body := labPostBody("shared-client-key", 1, 70000)
	for _, acc := range []string{"acc-a", "acc-b"} {
		st, data, _ := labDo(t, labHTTPClient, http.MethodPost, ts.URL+"/accounts/"+acc+"/orders", body, nil)
		if st != http.StatusOK {
			t.Fatalf("account %s status=%d body=%s", acc, st, data)
		}
	}
	if up.PlaceCalls.Load() != 2 {
		t.Fatalf("dispatch = %d, want 2 (same key, different accounts)", up.PlaceCalls.Load())
	}
}

// Callers without a client order id keep the historical behavior: every
// request is dispatched.
func TestOrderPlace_WithoutClientKeyDispatchesEveryTime(t *testing.T) {
	up := orderlab.New(2 * time.Millisecond)
	s := newLabServer(t, up)
	ts := newLabHTTPServer(t, s)
	body := `{"symbol":"005930","market":"KRX","side":"buy","type":"limit","quantity":1,"price":70000}`
	for i := 0; i < 3; i++ {
		st, data, _ := labDo(t, labHTTPClient, http.MethodPost, ts.URL+"/accounts/"+labAccount+"/orders", body, nil)
		if st != http.StatusOK {
			t.Fatalf("request %d status=%d body=%s", i, st, data)
		}
	}
	if up.PlaceCalls.Load() != 3 {
		t.Fatalf("dispatch = %d, want 3 without idempotency key", up.PlaceCalls.Load())
	}
}

// Concurrent modify and cancel on one order must be serialized at the broker
// (no overlapping intervals), terminal state must gate late writes, and the
// gateway's final view must match the simulated broker.
func TestOrderSerialize_ConcurrentModifyAndCancel(t *testing.T) {
	up := orderlab.New(15 * time.Millisecond)
	s := newLabServer(t, up)
	ts := newLabHTTPServer(t, s)
	base := ts.URL + "/accounts/" + labAccount + "/orders/"

	// Seed the order through the API so the coordinator tracks it.
	st, data, _ := labDo(t, labHTTPClient, http.MethodPost, ts.URL+"/accounts/"+labAccount+"/orders",
		labPostBody("serialize-seed", 10, 70000), nil)
	if st != http.StatusOK {
		t.Fatalf("seed place status=%d body=%s", st, data)
	}
	orderID := decodeLabEnvelope(t, data).Data.OrderID

	const ops = 12
	var wg sync.WaitGroup
	statuses := make([]int, ops)
	errBodies := make([][]byte, ops)
	wg.Add(ops)
	barrier := make(chan struct{})
	for i := 0; i < ops; i++ {
		go func(i int) {
			defer wg.Done()
			<-barrier
			var method, path, body string
			if i%2 == 0 {
				method = http.MethodPut
				path = base + orderID
				price := 70000 + i*100
				body = fmt.Sprintf(`{"price":%d}`, price)
			} else {
				method = http.MethodDelete
				path = base + orderID
				body = ""
			}
			req, _ := http.NewRequest(method, path, strings.NewReader(body))
			if body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := labHTTPClient.Do(req)
			if err != nil {
				t.Errorf("op %d transport error: %v", i, err)
				return
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			statuses[i] = resp.StatusCode
			errBodies[i] = raw
		}(i)
	}
	close(barrier)
	wg.Wait()

	// Every response is a definite success (200) or a terminal-conflict
	// rejection (409); nothing is a transport cut or 5xx.
	var conflicts int
	for i, st := range statuses {
		switch st {
		case http.StatusOK:
		case http.StatusConflict:
			conflicts++
			if !strings.Contains(string(errBodies[i]), "terminal state") {
				t.Fatalf("409 body %q is not a terminal-state rejection", string(errBodies[i]))
			}
		default:
			t.Fatalf("op %d unexpected status=%d body=%s", i, st, errBodies[i])
		}
	}

	events := up.Events()
	if overlap := orderlab.MaxOverlap(events, orderID); overlap > 1 {
		t.Fatalf("upstream operations for %s overlapped: max overlap=%d", orderID, overlap)
	}
	if got := s.orderFlow.ConflictRejects.Load(); got != int64(conflicts) {
		t.Fatalf("coordinator conflict count=%d but HTTP 409 count=%d", got, conflicts)
	}

	// Gateway status query must agree with the simulator's authoritative state.
	st, data, _ = labDo(t, labHTTPClient, http.MethodGet, base+orderID, "", nil)
	if st != http.StatusOK {
		t.Fatalf("GET order status=%d body=%s", st, data)
	}
	gotStatus := decodeLabEnvelope(t, data).Data.Status
	seeded, err := up.Order(orderID)
	if err != nil {
		t.Fatalf("upstream order missing: %v", err)
	}
	if gotStatus != seeded.Result.Status {
		t.Fatalf("gateway status=%s != broker status=%s", gotStatus, seeded.Result.Status)
	}

	// Once the order is terminal, further writes are refused locally; while it
	// stays pending, a fresh cancel converges it to cancelled and the next
	// modify is then refused.
	if seeded.Result.Status == broker.OrderStatusCancelled {
		st, data, _ = labDo(t, labHTTPClient, http.MethodPut, base+orderID, `{"price":71000}`, nil)
		if st != http.StatusConflict {
			t.Fatalf("modify after cancel status=%d want 409 body=%s", st, data)
		}
		before := up.ModifyCalls.Load()
		st, _, _ = labDo(t, labHTTPClient, http.MethodDelete, base+orderID, "", nil)
		if st != http.StatusConflict {
			t.Fatalf("repeat cancel after terminal status=%d want 409", st)
		}
		if up.ModifyCalls.Load() != before {
			t.Fatal("terminal guard let a modify reach the broker")
		}
	} else {
		st, data, _ = labDo(t, labHTTPClient, http.MethodDelete, base+orderID, "", nil)
		if st != http.StatusOK {
			t.Fatalf("converging cancel status=%d body=%s", st, data)
		}
		st, data, _ = labDo(t, labHTTPClient, http.MethodPut, base+orderID, `{"price":71000}`, nil)
		if st != http.StatusConflict {
			t.Fatalf("modify after converging cancel status=%d want 409 body=%s", st, data)
		}
	}
}

// An upstream timeout after the broker committed the order is reconciled via
// the client order lookup: the first caller still gets the real order, and the
// retry is served from the idempotency record without a second dispatch.
func TestOrderFailure_TimeoutReconcilesAndRetryDispatchesOnce(t *testing.T) {
	up := orderlab.New(20 * time.Millisecond)
	up.PlaceDelay = 400 * time.Millisecond
	up.SetPlaceMode(orderlab.ModeLostResponse)
	s := newLabServer(t, up, func(o *ServerOptions) { o.OrderOpTimeout = 150 * time.Millisecond })
	ts := newLabHTTPServer(t, s)
	url := ts.URL + "/accounts/" + labAccount + "/orders"

	key := "lost-response-1"
	body := labPostBody(key, 1, 70000)
	st, data, d := labDo(t, labHTTPClient, http.MethodPost, url, body, nil)
	if st != http.StatusOK {
		t.Fatalf("reconciled place status=%d body=%s (took %s)", st, data, d)
	}
	env := decodeLabEnvelope(t, data)
	if env.Data == nil || env.Data.OrderID == "" {
		t.Fatalf("reconciled response has no order: %s", data)
	}
	if up.PlaceCalls.Load() != 1 {
		t.Fatalf("PlaceOrder calls=%d want 1", up.PlaceCalls.Load())
	}
	if up.FindCalls.Load() < 1 {
		t.Fatal("expected reconciliation lookup by client order id")
	}
	if s.orderFlow.Reconciled.Load() != 1 {
		t.Fatalf("coordinator reconciled count=%d want 1", s.orderFlow.Reconciled.Load())
	}

	// Retry after the caller's own timeout: same key/params -> cached result.
	st, data, _ = labDo(t, labHTTPClient, http.MethodPost, url, body, nil)
	if st != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", st, data)
	}
	if decodeLabEnvelope(t, data).Data.OrderID != env.Data.OrderID {
		t.Fatal("retry returned a different order")
	}
	if up.PlaceCalls.Load() != 1 {
		t.Fatalf("PlaceOrder calls after retry=%d want 1", up.PlaceCalls.Load())
	}
}

// A definitive upstream rejection is an explicit failure and is cached for
// the same business key; retries do not re-dispatch.
func TestOrderFailure_DefinitiveRejectionCached(t *testing.T) {
	up := orderlab.New(5 * time.Millisecond)
	up.SetPlaceMode(orderlab.ModeReject)
	s := newLabServer(t, up)
	ts := newLabHTTPServer(t, s)
	url := ts.URL + "/accounts/" + labAccount + "/orders"
	body := labPostBody("reject-key-1", 1, 70000)

	st, data, _ := labDo(t, labHTTPClient, http.MethodPost, url, body, nil)
	if st != http.StatusBadRequest {
		t.Fatalf("rejected place status=%d want 400 body=%s", st, data)
	}
	if up.PlaceCalls.Load() != 1 {
		t.Fatalf("PlaceOrder calls=%d want 1", up.PlaceCalls.Load())
	}
	st, data, _ = labDo(t, labHTTPClient, http.MethodPost, url, body, nil)
	if st != http.StatusBadRequest {
		t.Fatalf("cached retry status=%d want 400 body=%s", st, data)
	}
	if up.PlaceCalls.Load() != 1 {
		t.Fatalf("PlaceOrder calls after retry=%d want 1", up.PlaceCalls.Load())
	}
}

// Real-listener shutdown: an in-flight 300ms place completes with 200 while
// Shutdown drains within the 5s budget; health flips to 503 draining then
// unavailable; a query during drain still returns 200; after shutdown the
// gate rejects new mutations with an explicit 503.
func TestOrderShutdown_DrainsInFlightAndHealthReflectsUnavailable(t *testing.T) {
	port := freeTCPPort(t)
	up := orderlab.New(20 * time.Millisecond) // queries stay fast
	up.PlaceDelay = 300 * time.Millisecond    // the in-flight place outlasts signal
	started := make(chan struct{}, 1)
	up.OnPlaceStart = func() {
		select {
		case started <- struct{}{}:
		default:
		}
	}

	s := NewWithBrokers("127.0.0.1", port,
		[]config.AccountConfig{{AccountID: labAccount}},
		map[string]broker.Broker{labAccount: up})
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run() }()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitHealthStatus(t, base, http.StatusOK, 5*time.Second)

	// Seed an order the query path can return during drain.
	seedID := up.SeedOrder(labAccount, "seed-drain-query", "005930", 1, 70000)

	// Launch the slow place and wait until the broker is actually processing it.
	type postResult struct {
		status int
		body   []byte
		err    error
		d      time.Duration
	}
	postCh := make(chan postResult, 1)
	go func() {
		start := time.Now()
		status, data, _ := labDo(t, labHTTPClient, http.MethodPost, base+"/accounts/"+labAccount+"/orders",
			labPostBody("shutdown-place-1", 1, 70000), nil)
		postCh <- postResult{status: status, body: data, d: time.Since(start)}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("place never reached the simulated upstream")
	}

	shutdownDone := make(chan time.Duration, 1)
	drainStart := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown returned error: %v", err)
		}
		shutdownDone <- time.Since(drainStart)
	}()

	// Health must report draining (503) while the slow request is in flight.
	waitHealthStatus(t, base, http.StatusServiceUnavailable, 2*time.Second)
	resp, err := labHTTPClient.Get(base + "/health")
	if err != nil {
		t.Fatalf("health during drain: %v", err)
	}
	healthBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(healthBody), `"draining"`) {
		t.Fatalf("health body during drain = %s, want draining", healthBody)
	}

	// Normal query traffic still gets a definite 200 during drain.
	qStatus, qBody, _ := labDo(t, labHTTPClient, http.MethodGet,
		base+"/accounts/"+labAccount+"/orders/"+seedID, "", nil)
	if qStatus != http.StatusOK {
		t.Fatalf("query during drain status=%d body=%s", qStatus, qBody)
	}

	select {
	case pr := <-postCh:
		if pr.err != nil {
			t.Fatalf("in-flight place transport error (connection cut?): %v", pr.err)
		}
		if pr.status != http.StatusOK {
			t.Fatalf("in-flight place status=%d body=%s", pr.status, pr.body)
		}
		if env := decodeLabEnvelope(t, pr.body); env.Data == nil || env.Data.OrderID == "" {
			t.Fatalf("in-flight place missing order: %s", pr.body)
		}
		t.Logf("in-flight place completed in %s", pr.d)
	case <-time.After(6 * time.Second):
		t.Fatal("in-flight place did not complete after shutdown")
	}

	select {
	case drainDur := <-shutdownDone:
		if drainDur > 5*time.Second {
			t.Fatalf("drain took %s, exceeds 5s budget", drainDur)
		}
		t.Logf("shutdown drain completed in %s (budget 5s)", drainDur)
	case <-time.After(6 * time.Second):
		t.Fatal("Shutdown did not return within budget")
	}

	select {
	case err := <-runErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Run returned unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after Shutdown")
	}

	// After drain: the in-process mux reports unavailable health and the
	// gate rejects new mutations with an explicit 503.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	s.router.Mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), `"unavailable"`) {
		t.Fatalf("post-shutdown health code=%d body=%s", rr.Code, rr.Body.String())
	}

	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/accounts/"+labAccount+"/orders",
		strings.NewReader(labPostBody("after-shutdown", 1, 70000)))
	req.Header.Set("Content-Type", "application/json")
	s.router.Mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("new order after shutdown status=%d want 503 body=%s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "shutting down") {
		t.Fatalf("gate rejection not explicit: %s", rr.Body.String())
	}
	if up.PlaceCalls.Load() != 1 {
		t.Fatalf("a post-shutdown order reached the broker: PlaceCalls=%d", up.PlaceCalls.Load())
	}

	// Reads remain served through the mux even after the phase is closed.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/accounts/"+labAccount+"/orders/"+seedID, nil)
	s.router.Mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("read after close status=%d body=%s", rr.Code, rr.Body.String())
	}
}

// A stuck upstream that ignores the drain deadline is canceled by the
// coordinator budget and the caller receives an explicit 504 well inside the
// 5s drain window; the connection is never cut without a response.
func TestOrderShutdown_StuckOperationFailsExplicitlyWithinBudget(t *testing.T) {
	port := freeTCPPort(t)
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

	s := NewWithBrokersOptions("127.0.0.1", port,
		[]config.AccountConfig{{AccountID: labAccount}},
		map[string]broker.Broker{labAccount: up},
		ServerOptions{
			Logger:         slog.New(slog.NewTextHandler(os.Stderr, nil)),
			OrderOpTimeout: 300 * time.Millisecond,
		})
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run() }()
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitHealthStatus(t, base, http.StatusOK, 5*time.Second)

	type postResult struct {
		status int
		body   []byte
		err    error
	}
	postCh := make(chan postResult, 1)
	go func() {
		status, data, _ := labDo(t, labHTTPClient, http.MethodPost, base+"/accounts/"+labAccount+"/orders",
			labPostBody("stall-place-1", 1, 70000), nil)
		postCh <- postResult{status: status, body: data}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled place never started")
	}

	drainDone := make(chan time.Duration, 1)
	drainStart := time.Now()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		drainDone <- time.Since(drainStart)
	}()

	select {
	case pr := <-postCh:
		if pr.err != nil {
			t.Fatalf("stuck request got transport error instead of explicit response: %v", pr.err)
		}
		if pr.status != http.StatusGatewayTimeout {
			t.Fatalf("stuck operation status=%d want 504 body=%s", pr.status, pr.body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stuck request was not explicitly failed")
	}

	select {
	case d := <-drainDone:
		if d > 5*time.Second {
			t.Fatalf("drain took %s > 5s", d)
		}
		t.Logf("stuck-operation shutdown drained in %s", d)
	case <-time.After(6 * time.Second):
		t.Fatal("Shutdown did not return")
	}

	select {
	case err := <-runErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Run error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return")
	}
}
