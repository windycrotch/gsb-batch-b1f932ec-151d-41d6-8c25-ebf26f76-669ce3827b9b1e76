package webhook

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gjovanovicst/auth_api/pkg/models"
	"github.com/google/uuid"
)

// ============================================================================
// Test fixtures
// ============================================================================

// gatedReceiver is a controllable webhook receiver. It records, per payload, how
// many requests are in flight concurrently, the peak concurrency and the total
// number of deliveries. When enter/release channels are set the handler signals
// arrival and waits for release (or for the client to give up), which lets a test
// disable an endpoint while an attempt is in flight.
type gatedReceiver struct {
	mu      sync.Mutex
	active  map[string]int
	peak    map[string]int
	total   map[string]int
	status  int
	enter   chan struct{} // signalled when a request starts (nil = no signal)
	release chan struct{} // non-nil: handler blocks until closed or the request is cancelled
	gotBody map[string]int
}

func newGatedReceiver(status int) *gatedReceiver {
	return &gatedReceiver{
		active:  map[string]int{},
		peak:    map[string]int{},
		total:   map[string]int{},
		gotBody: map[string]int{},
		status:  status,
	}
}

func (g *gatedReceiver) server() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		sum := sha256.Sum256(body)
		key := hex.EncodeToString(sum[:])

		g.mu.Lock()
		g.active[key]++
		if g.active[key] > g.peak[key] {
			g.peak[key] = g.active[key]
		}
		g.total[key]++
		g.gotBody[key]++
		enter := g.enter
		release := g.release
		g.mu.Unlock()

		if enter != nil {
			select {
			case enter <- struct{}{}:
			default:
			}
		}
		if release != nil {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}

		g.mu.Lock()
		g.active[key]--
		g.mu.Unlock()
		w.WriteHeader(g.status)
	}))
}

func (g *gatedReceiver) peakFor(payload string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.peak[payloadDedupKey(payload)]
}

func (g *gatedReceiver) totalFor(payload string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.total[payloadDedupKey(payload)]
}

// setGate installs the enter/release channels under the receiver lock so the
// test goroutine cannot race the HTTP handler reading them.
func (g *gatedReceiver) setGate(enter, release chan struct{}) {
	g.mu.Lock()
	g.enter = enter
	g.release = release
	g.mu.Unlock()
}

func newTestService(t *testing.T, receiver *httptest.Server) (*Service, *fakeStore, *models.WebhookEndpoint) {
	t.Helper()

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatalf("key: %v", err)
	}
	cipher, err := NewCipher(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	store := newFakeStore()
	svc := newService(store, cipher) // worker intentionally not started
	t.Cleanup(svc.Shutdown)

	secretEnc, keyVersion, err := cipher.Encrypt("whsec_test_secret")
	if err != nil {
		t.Fatalf("encrypt secret: %v", err)
	}
	ep := &models.WebhookEndpoint{
		ID:                    uuid.New(),
		AppID:                 uuid.New(),
		EventType:             "user.registered",
		URL:                   receiver.URL,
		SecretEnc:             secretEnc,
		SecretKeyVersion:      keyVersion,
		MaxAttempts:           1, // failures become dead letters immediately for tidy assertions
		RequestTimeoutSeconds: 10,
		Backoff:               BackoffExponential,
		IsActive:              true,
	}
	if err := store.CreateEndpoint(ep); err != nil {
		t.Fatalf("create endpoint: %v", err)
	}
	return svc, store, ep
}

// seedDead stores a terminal failure the way a spent retry budget would leave it.
func seedDead(store *fakeStore, ep *models.WebhookEndpoint, payload string) models.WebhookDelivery {
	d := models.WebhookDelivery{
		ID:         uuid.New(),
		EndpointID: ep.ID,
		AppID:      ep.AppID,
		EventType:  ep.EventType,
		Payload:    payload,
		Attempt:    1,
		Success:    false,
		DeadLetter: true,
		Status:     models.DeliveryStateDead,
		DedupKey:   payloadDedupKey(payload),
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}
	store.mu.Lock()
	store.deliveries[d.ID] = &d
	store.mu.Unlock()
	return d
}

func distinctPayloads(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = `{"event_type":"user.registered","n":` + itoa(i) + `}`
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func waitUntil(t *testing.T, timeout time.Duration, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s", timeout)
}

func (s *Service) inFlightLen() int {
	n := 0
	s.inFlight.Range(func(_, _ any) bool { n++; return true })
	return n
}

// ============================================================================
// Single redelivery
// ============================================================================

func TestRedeliverPersistsQueuedRowBeforeDelivery(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)

	source := seedDead(store, ep, `{"event_type":"user.registered","id":"a"}`)

	queued, err := svc.Redeliver(source.ID, "admin-1")
	if err != nil {
		t.Fatalf("Redeliver: %v", err)
	}
	if queued.Attempt.Status != models.DeliveryStateQueued {
		t.Fatalf("new attempt must be persisted as queued, got %q", queued.Attempt.Status)
	}
	if queued.Attempt.ID == source.ID {
		t.Fatal("a redelivery must create a new row, not reuse the source")
	}

	// The row exists in the store immediately — durability does not depend on the
	// HTTP call finishing.
	if _, err := store.GetDeliveryByID(queued.Attempt.ID); err != nil {
		t.Fatalf("queued row must be durable: %v", err)
	}

	waitUntil(t, 2*time.Second, func() bool {
		return len(store.activeCountPerPayload(ep.ID)) == 0
	})

	got, err := store.GetDeliveryByID(queued.Attempt.ID)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.Status != models.DeliveryStateSucceeded || !got.Success {
		t.Fatalf("attempt should succeed, got status=%q success=%v", got.Status, got.Success)
	}
	if store.auditCount() != 1 {
		t.Fatalf("exactly one audit entry expected, got %d", store.auditCount())
	}
}

func TestRedeliverRejectsInactiveAndDeletedEndpoint(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)
	source := seedDead(store, ep, `{"id":"b"}`)

	if err := store.UpdateEndpointActive(ep.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Redeliver(source.ID, "admin"); err != ErrEndpointInactive {
		t.Fatalf("disabled endpoint: want ErrEndpointInactive, got %v", err)
	}
	if _, err := svc.RedeliverAllFailed(ep.ID, "admin"); err != ErrEndpointInactive {
		t.Fatalf("disabled endpoint bulk: want ErrEndpointInactive, got %v", err)
	}
	if store.auditCount() != 0 {
		t.Fatal("rejected redeliveries must not write audit entries")
	}

	if err := store.UpdateEndpointActive(ep.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := store.SoftDeleteEndpoint(ep.ID); err != nil {
		t.Fatal(err)
	}
	// A soft-deleted endpoint is no longer found, so redelivery is refused.
	if _, err := svc.RedeliverAllFailed(ep.ID, "admin"); err != ErrEndpointNotFound {
		t.Fatalf("soft-deleted endpoint: want ErrEndpointNotFound, got %v", err)
	}
}

// ============================================================================
// Single-flight / concurrency
// ============================================================================

func TestConcurrentBulkRedeliveriesCollapseToSingleDelivery(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)

	payload := `{"event_type":"user.registered","id":"same"}`
	seedDead(store, ep, payload)

	// Hold the leader's HTTP attempt in flight so all concurrent callers enqueue
	// against an already-active delivery, making the collapse deterministic.
	enter := make(chan struct{}, 32)
	release := make(chan struct{})
	receiver.setGate(enter, release)

	const callers = 20
	var wg sync.WaitGroup
	results := make([]int, callers)
	errs := make([]error, callers)
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = svc.RedeliverAllFailed(ep.ID, "admin")
		}(i)
	}

	select {
	case <-enter:
	case <-time.After(2 * time.Second):
		t.Fatal("no delivery reached the blocked receiver")
	}
	wg.Wait() // all callers have now been served (leader or deduped joiner)

	queuedTotal := 0
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
		queuedTotal += results[i]
	}
	if queuedTotal != 1 {
		t.Fatalf("exactly one call may queue the attempt, total queued = %d", queuedTotal)
	}
	for key, n := range store.activeCountPerPayload(ep.ID) {
		if n > 1 {
			t.Fatalf("payload %s has %d active rows, want at most 1", key, n)
		}
	}

	close(release)
	waitUntil(t, 2*time.Second, func() bool {
		return len(store.activeCountPerPayload(ep.ID)) == 0 && svc.inFlightLen() == 0
	})

	if receiver.peakFor(payload) > 1 {
		t.Fatalf("receiver saw %d concurrent deliveries of one payload, want 1", receiver.peakFor(payload))
	}
	if receiver.totalFor(payload) != 1 {
		t.Fatalf("receiver got %d deliveries of one payload, want 1", receiver.totalFor(payload))
	}
	if store.auditCount() != 1 {
		t.Fatalf("audit entries must match real attempts 1:1, got %d", store.auditCount())
	}
	if svc.inFlightLen() != 0 {
		t.Fatalf("in-flight registry leaked %d entries", svc.inFlightLen())
	}
}

func TestRepeatedClicksNeverProduceTwoActiveRows(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	enter := make(chan struct{}, 1)
	release := make(chan struct{})
	receiver.setGate(enter, release)
	srv := receiver.server()
	defer srv.Close()
	defer close(release)
	svc, store, ep := newTestService(t, srv)
	payload := `{"id":"repeat"}`
	source := seedDead(store, ep, payload)

	// First click queues and the immediate dispatch starts an HTTP attempt.
	if _, err := svc.Redeliver(source.ID, "admin"); err != nil {
		t.Fatalf("first redeliver: %v", err)
	}
	<-enter // the first attempt is provably in flight now

	// The second click must collapse against the still-active first attempt.
	if _, err := svc.Redeliver(source.ID, "admin"); !errors.Is(err, ErrDuplicateActiveDelivery) {
		t.Fatalf("second redeliver must be a duplicate no-op, got %v", err)
	}

	release <- struct{}{} // let the first attempt finish
	waitUntil(t, 2*time.Second, func() bool {
		return len(store.activeCountPerPayload(ep.ID)) == 0
	})
	if receiver.totalFor(payload) != 1 {
		t.Fatalf("payload delivered %d times, want 1", receiver.totalFor(payload))
	}
}

func isDup(err error) bool {
	return errors.Is(err, ErrDuplicateActiveDelivery)
}

// ============================================================================
// Bulk cap and response accuracy
// ============================================================================

func TestBulkRedeliveryCapsAtFiftyAndCountsAccurately(t *testing.T) {
	receiver := newGatedReceiver(http.StatusInternalServerError) // failures stay terminal
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)

	payloads := distinctPayloads(70)
	for _, p := range payloads {
		seedDead(store, ep, p)
	}

	before := len(store.snapshotDeliveries())
	queued, err := svc.RedeliverAllFailed(ep.ID, "admin")
	if err != nil {
		t.Fatalf("RedeliverAllFailed: %v", err)
	}
	if queued != maxBulkRedeliveries {
		t.Fatalf("queued = %d, want %d", queued, maxBulkRedeliveries)
	}
	if store.auditCount() != maxBulkRedeliveries {
		t.Fatalf("audit rows = %d, want %d (audit must match real attempts)", store.auditCount(), maxBulkRedeliveries)
	}

	waitUntil(t, 2*time.Second, func() bool {
		return len(store.activeCountPerPayload(ep.ID)) == 0
	})

	newRows := len(store.snapshotDeliveries()) - before
	if newRows != maxBulkRedeliveries {
		t.Fatalf("%d new delivery rows, want %d", newRows, maxBulkRedeliveries)
	}
}

func TestBulkRedeliveryWithTwoHundredFailuresStillCaps(t *testing.T) {
	receiver := newGatedReceiver(http.StatusInternalServerError)
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)

	for _, p := range distinctPayloads(200) {
		seedDead(store, ep, p)
	}
	queued, err := svc.RedeliverAllFailed(ep.ID, "admin")
	if err != nil {
		t.Fatalf("RedeliverAllFailed: %v", err)
	}
	if queued != maxBulkRedeliveries {
		t.Fatalf("queued = %d, want cap %d", queued, maxBulkRedeliveries)
	}
	waitUntil(t, 2*time.Second, func() bool {
		return len(store.activeCountPerPayload(ep.ID)) == 0
	})
	if store.auditCount() != maxBulkRedeliveries {
		t.Fatalf("audit = %d, want %d", store.auditCount(), maxBulkRedeliveries)
	}
}

func TestBulkRedeliveryDedupsSamePayloadWithinOneCall(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)

	// Five dead attempts of one identical payload must collapse to one replay.
	payload := `{"id":"dup"}`
	for i := 0; i < 5; i++ {
		seedDead(store, ep, payload)
	}
	queued, err := svc.RedeliverAllFailed(ep.ID, "admin")
	if err != nil {
		t.Fatalf("RedeliverAllFailed: %v", err)
	}
	if queued != 1 {
		t.Fatalf("queued = %d, want 1 for a single payload", queued)
	}
	waitUntil(t, 2*time.Second, func() bool {
		return len(store.activeCountPerPayload(ep.ID)) == 0
	})
	if receiver.totalFor(payload) != 1 {
		t.Fatalf("receiver got %d calls for one payload, want 1", receiver.totalFor(payload))
	}
}

// ============================================================================
// Endpoint deactivated while in flight
// ============================================================================

func TestInFlightDeliveryFinishesButNeverRetriesAfterDisable(t *testing.T) {
	receiver := newGatedReceiver(http.StatusInternalServerError) // would normally retry
	enter := make(chan struct{}, 1)
	release := make(chan struct{})
	receiver.setGate(enter, release)
	srv := receiver.server()
	defer srv.Close()

	svc, store, ep := newTestService(t, srv)
	ep.MaxAttempts = 3 // a failure would normally schedule another attempt
	store.mu.Lock()
	store.endpoints[ep.ID].MaxAttempts = 3
	store.mu.Unlock()

	payload := `{"id":"inflight"}`
	source := seedDead(store, ep, payload)
	if _, err := svc.Redeliver(source.ID, "admin"); err != nil {
		t.Fatalf("redeliver: %v", err)
	}
	<-enter // the HTTP attempt is now in flight

	// Disable the endpoint while the attempt is running.
	if err := store.UpdateEndpointActive(ep.ID, false); err != nil {
		t.Fatal(err)
	}
	close(release) // let the in-flight attempt finish

	waitUntil(t, 2*time.Second, func() bool {
		return len(store.activeCountPerPayload(ep.ID)) == 0
	})

	rows := store.snapshotDeliveries()
	var newRow *models.WebhookDelivery
	for i := range rows {
		if rows[i].ID != source.ID {
			newRow = &rows[i]
		}
	}
	if newRow == nil {
		t.Fatal("redelivery row missing")
	}
	if newRow.NextRetryAt != nil {
		t.Fatalf("disabled endpoint must not schedule a retry, got NextRetryAt=%v", newRow.NextRetryAt)
	}
	if newRow.Status != models.DeliveryStateDead || !newRow.DeadLetter {
		t.Fatalf("attempt must end as a dead letter, got status=%q dead_letter=%v", newRow.Status, newRow.DeadLetter)
	}
}

// ============================================================================
// Shutdown and restart recovery
// ============================================================================

func TestShutdownRejectsNewAndSettlesOrRequeuesInFlight(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	release := make(chan struct{})
	receiver.setGate(nil, release) // block until the client cancels on shutdown
	srv := receiver.server()
	defer srv.Close()

	svc, store, ep := newTestService(t, srv)
	payload := `{"id":"shutdown"}`
	source := seedDead(store, ep, payload)
	if _, err := svc.Redeliver(source.ID, "admin"); err != nil {
		t.Fatalf("redeliver: %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool { return svc.inFlightLen() == 1 })

	// Once shutdown begins, every subsequent redelivery request must be refused
	// rather than queued. Issue them from many goroutines to cover the race where
	// a request reaches the service concurrently with the shutdown flag flipping.
	start := time.Now()
	svc.Shutdown() // cancels the blocked HTTP call and drains
	if elapsed := time.Since(start); elapsed > shutdownDrain+time.Second {
		t.Fatalf("shutdown took %s, must settle within %s", elapsed, shutdownDrain)
	}

	const callers = 16
	var wg sync.WaitGroup
	rejected := make(chan error, callers)
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			_, err := svc.RedeliverAllFailed(ep.ID, "admin")
			rejected <- err
		}()
	}
	wg.Wait()
	close(rejected)
	for err := range rejected {
		if err != ErrServiceStopped {
			t.Fatalf("post-shutdown redelivery want ErrServiceStopped, got %v", err)
		}
	}
	close(release)

	for _, d := range store.snapshotDeliveries() {
		if d.Status == models.DeliveryStateInFlight {
			t.Fatalf("delivery %s is still in_flight after shutdown", d.ID)
		}
	}
	// No delivery record was lost.
	if _, err := store.GetDeliveryByID(source.ID); err != nil {
		t.Fatalf("source record lost: %v", err)
	}
	var foundNew bool
	for _, d := range store.snapshotDeliveries() {
		if d.ID != source.ID {
			foundNew = true
			if d.Status != models.DeliveryStateQueued && d.Status != models.DeliveryStateDead &&
				d.Status != models.DeliveryStateScheduled && d.Status != models.DeliveryStateSucceeded {
				t.Fatalf("unexpected terminal state %q", d.Status)
			}
		}
	}
	if !foundNew {
		t.Fatal("the queued redelivery row disappeared during shutdown")
	}
}

func TestRecoverInterruptedRequeuesInFlightForWorker(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)

	// Simulate a hard crash: a row left in_flight with no process running it.
	payload := `{"id":"crash"}`
	d := seedDead(store, ep, payload)
	d.Status = models.DeliveryStateInFlight
	d.DeadLetter = false
	store.mu.Lock()
	store.deliveries[d.ID] = &d
	store.mu.Unlock()

	if err := svc.RecoverInterrupted(); err != nil {
		t.Fatalf("RecoverInterrupted: %v", err)
	}
	reloaded, err := store.GetDeliveryByID(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Status != models.DeliveryStateQueued {
		t.Fatalf("interrupted row must be requeued, got %q", reloaded.Status)
	}

	// The restarted worker claims and completes it.
	svc.processRetries()
	waitUntil(t, 2*time.Second, func() bool {
		got, _ := store.GetDeliveryByID(d.ID)
		return got.Status == models.DeliveryStateSucceeded
	})
}

func TestWorkerClaimsQueuedRowAfterRestart(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)

	// A queued row whose dispatcher died with the old process.
	payload := `{"id":"queued-restart"}`
	d := models.WebhookDelivery{
		ID:         uuid.New(),
		EndpointID: ep.ID,
		AppID:      ep.AppID,
		EventType:  ep.EventType,
		Payload:    payload,
		Attempt:    1,
		Status:     models.DeliveryStateQueued,
		DedupKey:   payloadDedupKey(payload),
		CreatedAt:  time.Now().UTC(),
		UpdatedAt:  time.Now().UTC(),
	}
	store.mu.Lock()
	store.deliveries[d.ID] = &d
	store.mu.Unlock()

	svc.processRetries()
	waitUntil(t, 2*time.Second, func() bool {
		got, _ := store.GetDeliveryByID(d.ID)
		return got.Status == models.DeliveryStateSucceeded
	})
	if receiver.totalFor(payload) != 1 {
		t.Fatalf("receiver got %d calls, want 1", receiver.totalFor(payload))
	}
}

// ============================================================================
// Repeated-round stress and response-time bounds
// ============================================================================

func TestTwentyRoundsOfConcurrentBulkRedeliveryStaySingleFlight(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)

	payload := `{"id":"stress"}`
	seedDead(store, ep, payload)

	const rounds, concurrency = 20, 10
	for round := 0; round < rounds; round++ {
		// A fresh gate blocks the round's HTTP attempt in flight, so the other
		// concurrent requests are guaranteed to enqueue while an active delivery
		// already exists. That makes the single-flight overlap deterministic
		// instead of depending on goroutine scheduling.
		enter := make(chan struct{}, concurrency)
		release := make(chan struct{})
		receiver.setGate(enter, release)

		results := make([]int, concurrency)
		var wg sync.WaitGroup
		wg.Add(concurrency)
		for i := 0; i < concurrency; i++ {
			go func(i int) {
				defer wg.Done()
				n, err := svc.RedeliverAllFailed(ep.ID, "admin")
				if err != nil {
					t.Errorf("round %d: %v", round, err)
				}
				results[i] = n
			}(i)
		}

		// The leader's HTTP attempt reaches the blocked receiver and stays there.
		select {
		case <-enter:
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: no delivery reached the receiver", round)
		}
		wg.Wait() // every request has now enqueued (or been deduplicated)

		queued := 0
		for _, n := range results {
			queued += n
		}
		if queued != 1 {
			t.Fatalf("round %d: %d attempts queued, want exactly 1 while one is in flight", round, queued)
		}
		for key, n := range store.activeCountPerPayload(ep.ID) {
			if n > 1 {
				t.Fatalf("round %d: payload %s has %d active rows", round, key, n)
			}
		}
		if receiver.peakFor(payload) > 1 {
			t.Fatalf("round %d: peak concurrent deliveries = %d, want 1", round, receiver.peakFor(payload))
		}

		close(release) // let the in-flight attempt finish
		waitUntil(t, 2*time.Second, func() bool {
			return len(store.activeCountPerPayload(ep.ID)) == 0 && svc.inFlightLen() == 0
		})
	}

	if receiver.peakFor(payload) > 1 {
		t.Fatalf("peak concurrent deliveries = %d, want 1", receiver.peakFor(payload))
	}
	if receiver.totalFor(payload) != rounds {
		t.Fatalf("receiver got %d deliveries, want exactly %d (one per overlapping round)", receiver.totalFor(payload), rounds)
	}
	if store.auditCount() != rounds {
		t.Fatalf("audit entries = %d, want %d (1:1 with real attempts)", store.auditCount(), rounds)
	}
}

func TestBulkRedeliveryLatencyStaysBounded(t *testing.T) {
	receiver := newGatedReceiver(http.StatusOK)
	srv := receiver.server()
	defer srv.Close()
	svc, store, ep := newTestService(t, srv)
	for _, p := range distinctPayloads(200) {
		seedDead(store, ep, p)
	}

	// The first call queues the 50-event batch and is the expensive one: one
	// indexed scan of 200 terminal rows plus up to 50 indexed inserts. Repeated
	// calls afterwards are cheap no-ops because those events already have active
	// attempts, which is exactly the steady state under repeated operator clicks.
	const iterations = 30
	latencies := make([]time.Duration, 0, iterations)
	for i := 0; i < iterations; i++ {
		// Let the previous batch settle so the queue state is stable between calls.
		waitUntil(t, 2*time.Second, func() bool { return len(store.activeCountPerPayload(ep.ID)) == 0 })

		start := time.Now()
		queued, err := svc.RedeliverAllFailed(ep.ID, "admin")
		latencies = append(latencies, time.Since(start))
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		if i == 0 && queued != maxBulkRedeliveries {
			t.Fatalf("first call queued %d, want %d", queued, maxBulkRedeliveries)
		}
	}

	p95 := percentile(latencies, 0.95)
	p99 := percentile(latencies, 0.99)
	if p95 > 300*time.Millisecond {
		t.Fatalf("P95 = %s, want <= 300ms (operation is one indexed 200-row scan plus <=50 indexed inserts)", p95)
	}
	if p99 > 600*time.Millisecond {
		t.Fatalf("P99 = %s, want <= 600ms", p99)
	}
}

func percentile(samples []time.Duration, q float64) time.Duration {
	out := append([]time.Duration(nil), samples...)
	// insertion sort is plenty for tens of samples
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	idx := int(float64(len(out)-1) * q)
	return out[idx]
}
