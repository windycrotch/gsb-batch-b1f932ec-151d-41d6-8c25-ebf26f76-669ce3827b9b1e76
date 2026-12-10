package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/openchami/magellan/internal/powerjob"
	"github.com/openchami/magellan/internal/server"
	_ "github.com/openchami/magellan/pkg/bmc/vendors"
	"github.com/openchami/magellan/pkg/secrets"
	"github.com/openchami/magellan/pkg/service"
	"github.com/openchami/magellan/pkg/test"
	"github.com/stmcginnis/gofish/schemas"
)

// newJobTestServer builds a Server with a static credential store and
// registers cleanup for both the service core and the job manager. When cfg.Jobs
// is nil the server wires its real service-backed executor.
func newJobTestServer(t *testing.T, cfg server.Config) (*server.Server, http.Handler) {
	t.Helper()
	svc := service.New(secrets.NewStaticStore("test", "test"))
	svc.Insecure = true
	t.Cleanup(svc.Close)
	srv := server.New(svc, cfg)
	t.Cleanup(func() { _ = srv.Close() })
	return srv, srv.Handler()
}

func waitJobView(t *testing.T, mgr *powerjob.Manager, id string, timeout time.Duration) powerjob.JobView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		v, err := mgr.Get(id)
		if err == nil && v.Terminal() {
			return v
		}
		time.Sleep(5 * time.Millisecond)
	}
	v, err := mgr.Get(id)
	t.Fatalf("job %s did not terminate within %v (status=%s err=%v)", id, timeout, v.Status, err)
	return v
}

func jobPostBody(bmcURI, op string, extra map[string]any) map[string]any {
	body := map[string]any{"bmc": bmcURI, "system": "Node0"}
	if op != "" {
		body["operation"] = op
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

// countingMock is a stateful Redfish mock that counts reset dispatches and
// tracks reset-handler overlap for serialization assertions.
type countingMock struct {
	t         *testing.T
	srv       *httptest.Server
	mu        sync.Mutex
	state     schemas.PowerState
	allowable []schemas.ResetType
	delay     time.Duration
	resets    atomic.Int64
	active    atomic.Int64
	maxActive atomic.Int64
}

func newCountingMockRedfish(t *testing.T, initial schemas.PowerState, allowable []schemas.ResetType, delay time.Duration) *countingMock {
	t.Helper()
	m := &countingMock{t: t, state: initial, allowable: allowable, delay: delay}
	mux := chi.NewMux()
	mux.HandleFunc("/redfish/v1/", test.Make(test.RESPONSE_ServiceRoot))
	mux.HandleFunc("/redfish/v1", test.Make(test.RESPONSE_ServiceRoot))
	mux.HandleFunc("/redfish/v1/Systems", test.Make(test.RESPONSE_Systems))
	mux.HandleFunc("/redfish/v1/Chassis", test.Make(`{
		"@odata.id": "/redfish/v1/Chassis",
		"@odata.type": "#ChassisCollection.ChassisCollection",
		"Name": "Chassis Collection",
		"Members": [],
		"Members@odata.count": 0
	}`))
	mux.HandleFunc("/redfish/v1/Managers", test.Make(test.RESPONSE_Managers))
	mux.HandleFunc("/redfish/v1/Managers/bmc", test.Make(test.RESPONSE_Manager))
	mux.HandleFunc("/redfish/v1/Managers/bmc/EthernetInterfaces", test.Make(test.RESPONSE_EthernetInterfaceCollection))
	mux.HandleFunc("/redfish/v1/Managers/bmc/EthernetInterfaces/1", test.Make(test.RESPONSE_ManagerEthernetInterface))
	mux.HandleFunc("/redfish/v1/Systems/Node0", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		state := m.state
		allow := m.allowable
		m.mu.Unlock()
		_, _ = w.Write([]byte(countingSystemJSON(state, allow)))
	})
	mux.HandleFunc("/redfish/v1/Systems/Node0/Actions/ComputerSystem.Reset", func(w http.ResponseWriter, r *http.Request) {
		var b struct{ ResetType string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		m.resets.Add(1)
		cur := m.active.Add(1)
		for {
			old := m.maxActive.Load()
			if cur <= old || m.maxActive.CompareAndSwap(old, cur) {
				break
			}
		}
		if m.delay > 0 {
			time.Sleep(m.delay)
		}
		m.active.Add(-1)
		m.mu.Lock()
		switch schemas.ResetType(b.ResetType) {
		case schemas.OnResetType, schemas.ForceOnResetType:
			m.state = schemas.OnPowerState
		case schemas.ForceOffResetType, schemas.GracefulShutdownResetType:
			m.state = schemas.OffPowerState
		}
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	m.srv = httptest.NewTLSServer(mux)
	t.Cleanup(m.srv.Close)
	return m
}

func countingSystemJSON(state schemas.PowerState, allowable []schemas.ResetType) string {
	vals := make([]string, 0, len(allowable))
	for _, rt := range allowable {
		vals = append(vals, string(rt))
	}
	b, _ := json.Marshal(vals)
	return fmt.Sprintf(`{
		"@odata.id": "/redfish/v1/Systems/Node0",
		"@odata.type": "#ComputerSystem.v1_5_0.ComputerSystem",
		"Id": "Node0", "Name": "Node0", "PowerState": "%s",
		"Actions": { "#ComputerSystem.Reset": {
			"ResetType@Redfish.AllowableValues": %s,
			"target": "/redfish/v1/Systems/Node0/Actions/ComputerSystem.Reset"
		}}
	}`, state, string(b))
}

// fakeJobExecutor is a controllable in-memory executor for HTTP-level engine
// tests; it records calls and can delay/block.
type fakeJobExecutor struct {
	calls     atomic.Int64
	delay     time.Duration
	started   chan struct{} // closed once when Execute begins (optional)
	release   chan struct{} // when set, Execute blocks until it closes or ctx ends
	startOnce sync.Once
}

func (f *fakeJobExecutor) Execute(ctx context.Context, req powerjob.Request) (*powerjob.Result, error) {
	f.calls.Add(1)
	if f.started != nil {
		f.startOnce.Do(func() { close(f.started) })
	}
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &powerjob.Result{Dispatched: true}, nil
}

func newFakeJobManager(t *testing.T, exec powerjob.Executor, cap int) *powerjob.Manager {
	t.Helper()
	mgr := powerjob.New(powerjob.Config{Executor: exec, MaxCompleted: cap})
	t.Cleanup(func() { _ = mgr.Close() })
	return mgr
}

func TestPowerJobCreateAndQuery(t *testing.T) {
	mock := newCountingMockRedfish(t, schemas.OffPowerState,
		[]schemas.ResetType{schemas.OnResetType, schemas.ForceOffResetType, schemas.GracefulShutdownResetType, schemas.ForceRestartResetType}, 0)
	srv, h := newJobTestServer(t, server.Config{})

	rec := do(t, h, http.MethodPost, "/v1/power/jobs",
		jobPostBody(mock.srv.URL, "on", nil), nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST /v1/power/jobs = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	created := decodeBody(t, rec)
	id, _ := created["id"].(string)
	if id == "" || created["jobId"] != id {
		t.Fatalf("create response missing stable id/jobId: %v", created)
	}
	if created["status"] != string(powerjob.StatusQueued) && created["status"] != string(powerjob.StatusRunning) {
		t.Fatalf("initial status = %v, want queued/running", created["status"])
	}

	view := waitJobView(t, srv.Jobs, id, 10*time.Second)
	if view.Status != powerjob.StatusSucceeded {
		t.Fatalf("job terminal = %s/%s err=%s", view.Status, view.Reason, view.Error)
	}

	// Query through the HTTP endpoint, including the /v1/jobs alias.
	rec = do(t, h, http.MethodGet, "/v1/power/jobs/"+id, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET job = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	got := decodeBody(t, rec)
	if got["id"] != id || got["status"] != "succeeded" {
		t.Fatalf("GET job body = %v", got)
	}
	rec = do(t, h, http.MethodGet, "/v1/jobs/"+id, nil, nil)
	if rec.Code != http.StatusOK || decodeBody(t, rec)["id"] != id {
		t.Fatalf("alias GET /v1/jobs/%s = %d body=%s", id, rec.Code, rec.Body.String())
	}
	if mock.resets.Load() != 1 {
		t.Fatalf("BMC reset dispatches = %d, want 1", mock.resets.Load())
	}
}

func TestPowerJobUnknownIDReturns404(t *testing.T) {
	_, h := newJobTestServer(t, server.Config{Jobs: newFakeJobManager(t, &fakeJobExecutor{}, 1000)})
	rec := do(t, h, http.MethodGet, "/v1/power/jobs/job_does_not_exist", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown job GET = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["code"] != powerjob.CodeJobNotFound {
		t.Fatalf("error code = %v, want %s", body["code"], powerjob.CodeJobNotFound)
	}
	rec = do(t, h, http.MethodGet, "/v1/jobs/job_does_not_exist", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("alias unknown GET = %d, want 404", rec.Code)
	}
}

func TestPowerJobEvictedReturnsExpiredNot500(t *testing.T) {
	const cap = 10
	mgr := newFakeJobManager(t, &fakeJobExecutor{}, cap)
	_, h := newJobTestServer(t, server.Config{Jobs: mgr})

	var firstID string
	const total = cap + 5
	for i := 0; i < total; i++ {
		rec := do(t, h, http.MethodPost, "/v1/power/jobs",
			map[string]any{"bmc": fmt.Sprintf("https://bmc-%d", i%3), "system": "Node0", "operation": "on"}, nil)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("post %d = %d: %s", i, rec.Code, rec.Body.String())
		}
		if i == 0 {
			firstID = decodeBody(t, rec)["id"].(string)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := mgr.Stats()
		if st.EvictedIDs >= total-cap {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	rec := do(t, h, http.MethodGet, "/v1/power/jobs/"+firstID, nil, nil)
	if rec.Code != http.StatusGone {
		t.Fatalf("evicted job GET = %d, want 410; body=%s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["code"] != powerjob.CodeJobExpired || body["expired"] != true {
		t.Fatalf("expired body = %v, want code=%s expired=true", body, powerjob.CodeJobExpired)
	}

	rec = do(t, h, http.MethodGet, "/v1/power/jobs/job_never_existed", nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("never-existing GET = %d, want 404 (expired must not be conflated)", rec.Code)
	}
	if st := mgr.Stats(); st.CompletedRecords > cap {
		t.Fatalf("resident completed records = %d > cap %d", st.CompletedRecords, cap)
	}
}

func TestPowerJobIdempotencyHeaderSameJobOneDispatch(t *testing.T) {
	exec := &fakeJobExecutor{}
	mgr := newFakeJobManager(t, exec, 1000)
	_, h := newJobTestServer(t, server.Config{Jobs: mgr})
	body := map[string]any{"bmc": "https://idem-header", "system": "Node0", "operation": "off"}

	rec1 := do(t, h, http.MethodPost, "/v1/power/jobs", body,
		map[string]string{"Idempotency-Key": "idem-header-key-1"})
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("first post = %d: %s", rec1.Code, rec1.Body.String())
	}
	id1 := decodeBody(t, rec1)["id"].(string)

	rec2 := do(t, h, http.MethodPost, "/v1/power/jobs", body,
		map[string]string{"Idempotency-Key": "idem-header-key-1"})
	if rec2.Code != http.StatusOK {
		t.Fatalf("replay post = %d, want 200; body=%s", rec2.Code, rec2.Body.String())
	}
	b2 := decodeBody(t, rec2)
	if b2["id"] != id1 {
		t.Fatalf("replay id = %v, want same job %s", b2["id"], id1)
	}
	waitJobView(t, mgr, id1, 2*time.Second)
	if exec.calls.Load() != 1 {
		t.Fatalf("executor calls = %d, want exactly 1 for repeated idempotent submit", exec.calls.Load())
	}
}

func TestPowerJobIdempotencyBodyKeyEndToEndOneBmcDispatch(t *testing.T) {
	mock := newCountingMockRedfish(t, schemas.OffPowerState,
		[]schemas.ResetType{schemas.OnResetType, schemas.ForceOffResetType, schemas.GracefulShutdownResetType, schemas.ForceRestartResetType}, 0)
	srv, h := newJobTestServer(t, server.Config{})
	body := jobPostBody(mock.srv.URL, "on", map[string]any{"idempotencyKey": "e2e-idem-key"})

	rec1 := do(t, h, http.MethodPost, "/v1/power/jobs", body, nil)
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("first post = %d: %s", rec1.Code, rec1.Body.String())
	}
	id1 := decodeBody(t, rec1)["id"].(string)
	rec2 := do(t, h, http.MethodPost, "/v1/power/jobs", body, nil)
	if rec2.Code != http.StatusOK || decodeBody(t, rec2)["id"] != id1 {
		t.Fatalf("duplicate body-key post did not return same job: code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	waitJobView(t, srv.Jobs, id1, 10*time.Second)
	if mock.resets.Load() != 1 {
		t.Fatalf("BMC reset hits = %d, want exactly 1 despite duplicate submission", mock.resets.Load())
	}
}

// TestConcurrentSameTargetSerializedOverHTTP fires many concurrent job
// submissions at one BMC target and asserts the BMC reset handler never sees
// two overlapping dispatches for that target.
func TestConcurrentSameTargetSerializedOverHTTP(t *testing.T) {
	mock := newCountingMockRedfish(t, schemas.OffPowerState,
		[]schemas.ResetType{schemas.OnResetType, schemas.ForceOffResetType, schemas.GracefulShutdownResetType, schemas.ForceRestartResetType},
		60*time.Millisecond)
	srv, h := newJobTestServer(t, server.Config{})

	const n = 8
	type postResult struct {
		code int
		id   string
	}
	results := make(chan postResult, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := do(t, h, http.MethodPost, "/v1/power/jobs",
				jobPostBody(mock.srv.URL, "on", nil), nil)
			id, _ := decodeBody(t, rec)["id"].(string)
			results <- postResult{code: rec.Code, id: id}
		}()
	}
	wg.Wait()
	close(results)

	ids := make([]string, 0, n)
	for r := range results {
		if r.code != http.StatusAccepted || r.id == "" {
			t.Fatalf("concurrent post result code=%d id=%q", r.code, r.id)
		}
		ids = append(ids, r.id)
	}
	for _, id := range ids {
		v := waitJobView(t, srv.Jobs, id, 20*time.Second)
		if v.Status != powerjob.StatusSucceeded {
			t.Fatalf("job %s terminal=%s reason=%s error=%s", id, v.Status, v.Reason, v.Error)
		}
	}
	if got := mock.maxActive.Load(); got != 1 {
		t.Fatalf("max overlapping BMC resets for one target = %d, want 1 (serialization violated)", got)
	}
	if got := mock.resets.Load(); got != n {
		t.Fatalf("total BMC resets = %d, want %d (each accepted job runs once, serially)", got, n)
	}
}

// TestConcurrentTwentyTargetsAcceptanceP95 encodes the 20-distinct-target
// acceptance budget: all submissions are accepted and the P95 acceptance
// latency stays under 200ms (the executor is a no-op, so BMC time is excluded).
func TestConcurrentTwentyTargetsAcceptanceP95(t *testing.T) {
	mgr := newFakeJobManager(t, &fakeJobExecutor{}, 10000)
	_, h := newJobTestServer(t, server.Config{Jobs: mgr})

	const n = 20
	latencies := make([]time.Duration, n)
	codes := make([]int, n)
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := map[string]any{
				"bmc":       fmt.Sprintf("https://target-%02d.example", i),
				"system":    "Node0",
				"operation": "on",
			}
			b, _ := json.Marshal(body)
			req := httptest.NewRequest(http.MethodPost, "/v1/power/jobs", bytes.NewReader(b))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			s := time.Now()
			h.ServeHTTP(rec, req)
			latencies[i] = time.Since(s)
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()
	wall := time.Since(start)
	for i, c := range codes {
		if c != http.StatusAccepted {
			t.Fatalf("target %d accepted code = %d, want 202", i, c)
		}
	}
	p95 := percentileDuration(latencies, 0.95)
	t.Logf("20 targets acceptance: wall=%v P95=%v max=%v", wall, p95, maxDuration(latencies))
	if p95 > 200*time.Millisecond {
		t.Fatalf("acceptance P95 = %v exceeds 200ms budget", p95)
	}
}

// TestPowerQueueFiftySequentialP95Budget encodes the single-machine 50-job
// queue/query overhead budget (P95 <= 50ms, BMC roundtrip excluded).
func TestPowerQueueFiftySequentialP95Budget(t *testing.T) {
	mgr := newFakeJobManager(t, &fakeJobExecutor{}, 1000)
	req := powerjob.Request{
		Target:    powerjob.Target{BMC: "https://single-machine", System: "Node0"},
		Kind:      powerjob.KindOperation,
		Operation: "on",
	}
	latencies := make([]time.Duration, 0, 50)
	for i := 0; i < 50; i++ {
		s := time.Now()
		v, _, err := mgr.Submit(context.Background(), req)
		if err != nil {
			t.Fatalf("submit %d: %v", i, err)
		}
		if _, err := mgr.Get(v.ID); err != nil {
			t.Fatalf("get %d: %v", i, err)
		}
		latencies = append(latencies, time.Since(s))
		waitJobView(t, mgr, v.ID, 2*time.Second) // sequential execution; measured span excludes it
	}
	p95 := percentileDuration(latencies, 0.95)
	t.Logf("50 sequential queue+query overhead: P95=%v max=%v (clock resolution in this environment may quantize tiny spans)", p95, maxDuration(latencies))
	if p95 > 50*time.Millisecond {
		t.Fatalf("queue/query P95 = %v exceeds 50ms budget", p95)
	}
}

// TestShutdownListenAndServeDrainsToUnconfirmed verifies the signal-driven
// shutdown path wired through Server.ListenAndServe: it returns within the
// 15s budget and the in-flight job ends in the recognizable unconfirmed
// terminal state.
func TestShutdownListenAndServeDrainsToUnconfirmed(t *testing.T) {
	exec := &fakeJobExecutor{started: make(chan struct{}), release: make(chan struct{})}
	mgr := powerjob.New(powerjob.Config{
		Executor:     exec,
		DrainTimeout: 200 * time.Millisecond,
		Winddown:     100 * time.Millisecond,
	})
	t.Cleanup(func() { _ = mgr.Close() })

	svc := service.New(secrets.NewStaticStore("test", "test"))
	t.Cleanup(svc.Close)
	srv := server.New(svc, server.Config{Jobs: mgr, Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = srv.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe(ctx) }()

	v, _, err := mgr.Submit(context.Background(), powerjob.Request{
		Target:    powerjob.Target{BMC: "https://shutdown-bmc", System: "Node0"},
		Kind:      powerjob.KindOperation,
		Operation: "on",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Wait until the executor has entered its blocked phase.
	select {
	case <-exec.started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocking executor never started")
	}

	start := time.Now()
	cancel()
	select {
	case err := <-serveErr:
		if err != nil {
			t.Fatalf("ListenAndServe returned error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("ListenAndServe did not exit within the 15s shutdown budget")
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Fatalf("shutdown elapsed %v > 15s", d)
	}

	got, err := mgr.Get(v.ID)
	if err != nil {
		t.Fatalf("Get job after shutdown: %v", err)
	}
	if got.Status != powerjob.StatusUnconfirmed || got.Reason != powerjob.ReasonShutdown {
		t.Fatalf("in-flight job after shutdown = %s/%s, want unconfirmed/%s",
			got.Status, got.Reason, powerjob.ReasonShutdown)
	}
}

// TestPowerJobUnsupportedOperationFailsWithoutRetry verifies the BMC error
// taxonomy end-to-end through the real Redfish stack: an operation the target
// does not advertise terminates the job as failed with
// unsupported_operation and no reset POST is ever sent (no retry).
func TestPowerJobUnsupportedOperationFailsWithoutRetry(t *testing.T) {
	// The mock advertises only "On"; operation "off" needs
	// GracefulShutdown/ForceOff and therefore cannot be resolved.
	mock := newCountingMockRedfish(t, schemas.OnPowerState,
		[]schemas.ResetType{schemas.OnResetType}, 0)
	srv, h := newJobTestServer(t, server.Config{})

	rec := do(t, h, http.MethodPost, "/v1/power/jobs",
		jobPostBody(mock.srv.URL, "off", nil), nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submit = %d: %s", rec.Code, rec.Body.String())
	}
	id := decodeBody(t, rec)["id"].(string)
	v := waitJobView(t, srv.Jobs, id, 10*time.Second)
	if v.Status != powerjob.StatusFailed || v.ErrorCode != powerjob.CodeUnsupported {
		t.Fatalf("unsupported job = %s code=%s error=%s, want failed/%s",
			v.Status, v.ErrorCode, v.Error, powerjob.CodeUnsupported)
	}
	if v.Attempts != 1 {
		t.Fatalf("attempts=%d, want 1", v.Attempts)
	}
	if mock.resets.Load() != 0 {
		t.Fatalf("reset POST count = %d, want 0 (unsupported must not dispatch/retry)", mock.resets.Load())
	}

	// The legacy synchronous endpoint maps the same failure to 422.
	rec = do(t, h, http.MethodPost, "/v1/power",
		jobPostBody(mock.srv.URL, "off", nil), nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("legacy unsupported POST = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}
}

// TestPowerLegacyEndpointReturnsJobIDAndTrackable keeps the original POST
// /v1/power contract working while exposing the job identifier.
func TestPowerLegacyEndpointReturnsJobIDAndTrackable(t *testing.T) {
	mock := newCountingMockRedfish(t, schemas.OffPowerState,
		[]schemas.ResetType{schemas.OnResetType, schemas.ForceOffResetType, schemas.GracefulShutdownResetType, schemas.ForceRestartResetType}, 0)
	srv, h := newJobTestServer(t, server.Config{})

	rec := do(t, h, http.MethodPost, "/v1/power",
		jobPostBody(mock.srv.URL, "on", nil), nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("legacy POST = %d, want 202; body=%s", rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	if body["issued"] != true {
		t.Fatalf("legacy body lost 'issued': %v", body)
	}
	id, _ := body["jobId"].(string)
	if id == "" {
		t.Fatalf("legacy response missing jobId: %v", body)
	}
	v := waitJobView(t, srv.Jobs, id, 10*time.Second)
	if v.Status != powerjob.StatusSucceeded {
		t.Fatalf("legacy-backed job = %s/%s", v.Status, v.Reason)
	}
}

// BenchmarkPowerQueue measures manager Submit+Get overhead for a single
// target with an instant executor (BMC roundtrip excluded), matching the
// PowerQueue probe budget (P95 well under 50ms).
func BenchmarkPowerQueue(b *testing.B) {
	mgr := powerjob.New(powerjob.Config{
		Executor:     &fakeJobExecutor{},
		MaxCompleted: 100000,
	})
	b.Cleanup(func() { _ = mgr.Close() })
	req := powerjob.Request{
		Target:    powerjob.Target{BMC: "https://benchmark-single-machine", System: "Node0"},
		Kind:      powerjob.KindOperation,
		Operation: "on",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, _, err := mgr.Submit(context.Background(), req)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := mgr.Get(v.ID); err != nil {
			b.Fatal(err)
		}
	}
}

// ---- small latency helpers (kept local to the server test package) ----

func percentileDuration(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	sorted := append([]time.Duration(nil), d...)
	for i := 1; i < len(sorted); i++ {
		for j := i; j > 0 && sorted[j] < sorted[j-1]; j-- {
			sorted[j], sorted[j-1] = sorted[j-1], sorted[j]
		}
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

func maxDuration(d []time.Duration) time.Duration {
	var m time.Duration
	for _, x := range d {
		if x > m {
			m = x
		}
	}
	return m
}
