package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	browserv1 "github.com/alcounit/browser-controller/apis/browser/v1"
	browserclient "github.com/alcounit/browser-service/pkg/client/browser"
	"github.com/alcounit/browser-service/pkg/event"
	"github.com/alcounit/selenosis/v2/pkg/ipuuid"
)

// lifecycleClient records Create/Delete calls so tests can assert that a
// cancelled or failed create cleans up the resource it requested.
type lifecycleClient struct {
	mu      sync.Mutex
	stream  browserclient.EventStream
	created []string
	deleted []string
}

func (c *lifecycleClient) Create(ctx context.Context, namespace string, browser *browserv1.Browser) (*browserv1.Browser, error) {
	c.mu.Lock()
	c.created = append(c.created, browser.GetName())
	c.mu.Unlock()
	return browser, nil
}

func (c *lifecycleClient) Get(ctx context.Context, namespace, name string) (*browserv1.Browser, error) {
	return nil, nil
}

func (c *lifecycleClient) Delete(ctx context.Context, namespace, name string) error {
	c.mu.Lock()
	c.deleted = append(c.deleted, name)
	c.mu.Unlock()
	return nil
}

func (c *lifecycleClient) List(ctx context.Context, namespace string) ([]*browserv1.Browser, error) {
	return nil, nil
}

func (c *lifecycleClient) Events(ctx context.Context, namespace string, opts ...event.EventsOption) (browserclient.EventStream, error) {
	return c.stream, nil
}

func (c *lifecycleClient) createdNames() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.created...)
}

func (c *lifecycleClient) deletedNames() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.deleted...)
}

// lifecycleStream is a stream whose channels stay open until the test closes
// them, so a create can be cancelled while it is still waiting for readiness.
type lifecycleStream struct {
	events chan *event.BrowserEvent
	errs   chan error
	once   sync.Once
}

func newLifecycleStream() *lifecycleStream {
	return &lifecycleStream{
		events: make(chan *event.BrowserEvent, 4),
		errs:   make(chan error, 2),
	}
}

func (s *lifecycleStream) Events() <-chan *event.BrowserEvent { return s.events }
func (s *lifecycleStream) Errors() <-chan error               { return s.errs }
func (s *lifecycleStream) Close() {
	s.once.Do(func() {
		close(s.events)
		close(s.errs)
	})
}

func TestCancelledCreateCleansUpBrowserAndSkipsResponse(t *testing.T) {
	stream := newLifecycleStream()
	client := &lifecycleClient{stream: stream}
	svc := NewService(client, ServiceConfig{Namespace: "ns", BrowserStartTimeout: 30 * time.Second})

	ctx, cancel := context.WithCancel(context.Background())
	req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil).WithContext(ctx)
	rw := httptest.NewRecorder()

	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.WebDriverNewSession(rw, req)
	}()

	// Wait until the browser resource has been requested, then drop the client.
	waitForCreated(t, client, 1)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("create did not stop within 2s of the client disconnecting")
	}

	deleted := client.deletedNames()
	if len(deleted) != 1 {
		t.Fatalf("expected exactly one browser to be cleaned up, got %v", deleted)
	}
	if deleted[0] != client.createdNames()[0] {
		t.Fatalf("cleaned up %q, want the created resource %q", deleted[0], client.createdNames()[0])
	}
	if rw.Code != http.StatusOK || rw.Body.Len() != 0 {
		t.Fatalf("expected no response write to a disconnected client, got code=%d body=%q", rw.Code, rw.Body.String())
	}
}

func TestFailedCreateCleansUpBrowser(t *testing.T) {
	stream := newLifecycleStream()
	stream.events <- &event.BrowserEvent{Browser: failedBrowser("ImagePullBackOff")}
	client := &lifecycleClient{stream: stream}
	svc := NewService(client, ServiceConfig{Namespace: "ns", BrowserStartTimeout: time.Second})
	req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil)
	rw := httptest.NewRecorder()

	svc.WebDriverNewSession(rw, req)

	if rw.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d", rw.Code)
	}
	if deleted := client.deletedNames(); len(deleted) != 1 {
		t.Fatalf("expected the failed browser to be cleaned up, got %v", deleted)
	}
}

func TestStreamClosedCreateCleansUpBrowser(t *testing.T) {
	client := &lifecycleClient{stream: newClosedEventsStream()}
	svc := NewService(client, ServiceConfig{Namespace: "ns", BrowserStartTimeout: time.Second})
	req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil)
	rw := httptest.NewRecorder()

	svc.WebDriverNewSession(rw, req)

	if rw.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d", rw.Code)
	}
	if deleted := client.deletedNames(); len(deleted) != 1 {
		t.Fatalf("expected the half-baked browser to be cleaned up, got %v", deleted)
	}
}

func TestCreateSessionResponseRewritesSessionId(t *testing.T) {
	client := &lifecycleClient{stream: runningStream("127.0.0.1")}
	svc := NewService(client, ServiceConfig{Namespace: "ns", SidecarPort: "4444", BrowserStartTimeout: time.Second})

	setTestTransport(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return response(http.StatusOK, `{"value":{"sessionId":"upstream-1"}}`), nil
	}))

	req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil)
	rw := httptest.NewRecorder()
	svc.WebDriverNewSession(rw, req)

	if rw.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rw.Code, rw.Body.String())
	}

	var payload map[string]any
	if err := json.Unmarshal(rw.Body.Bytes(), &payload); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	value, ok := payload["value"].(map[string]any)
	if !ok {
		t.Fatalf("expected value object, got %#v", payload)
	}
	want, _ := ipuuid.IPToUUID(net.ParseIP("127.0.0.1"))
	if got := value["sessionId"]; got != want.String() {
		t.Fatalf("sessionId = %v, want pod-derived %q", got, want.String())
	}
}

func TestConcurrentCreatesReturnUniqueSessionIds(t *testing.T) {
	const n = 8

	setTestTransport(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		// Upstream deliberately returns the same id for every create, mirroring
		// a shared browser image that does not isolate its own session ids.
		return response(http.StatusOK, `{"value":{"sessionId":"shared-upstream"}}`), nil
	}))

	var (
		mu      sync.Mutex
		seen    = map[string]string{}
		failed  bool
		wg      sync.WaitGroup
		created int
	)

	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			// Each created pod gets its own IP, exactly as the controller
			// allocates one per Browser. The upstream id is shared on purpose.
			podIP := net.IPv4(127, 0, 0, byte(1+i)).String()
			stream := runningStream(podIP)
			client := &lifecycleClient{stream: stream}
			svc := NewService(client, ServiceConfig{Namespace: "ns", SidecarPort: "4444", BrowserStartTimeout: time.Second})
			req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil)
			rw := httptest.NewRecorder()
			svc.WebDriverNewSession(rw, req)

			var payload map[string]any
			if err := json.Unmarshal(rw.Body.Bytes(), &payload); err != nil {
				mu.Lock()
				failed = true
				mu.Unlock()
				return
			}
			value, ok := payload["value"].(map[string]any)
			if !ok {
				mu.Lock()
				failed = true
				mu.Unlock()
				return
			}
			id, _ := value["sessionId"].(string)
			mu.Lock()
			seen[id] = podIP
			created++
			mu.Unlock()
		}(i)
	}
	wg.Wait()

	if failed {
		t.Fatal("one or more creates returned an undecodable response")
	}
	if created != n {
		t.Fatalf("expected %d successful creates, got %d", n, created)
	}
	if len(seen) != n {
		t.Fatalf("expected %d unique session ids, got %d: %v", n, len(seen), seen)
	}

	// Every returned id must resolve back to the pod that created it, so a
	// follow-up proxy request cannot land on another session's pod.
	for id, podIP := range seen {
		gotIP, err := parseSessionID(id)
		if err != nil {
			t.Fatalf("session id %q does not parse: %v", id, err)
		}
		if gotIP.String() != podIP {
			t.Fatalf("session id %q resolves to %s, want %s", id, gotIP, podIP)
		}
	}
}

func TestShutdownStopsWaitingCreate(t *testing.T) {
	stream := newLifecycleStream()
	client := &lifecycleClient{stream: stream}
	svc := NewService(client, ServiceConfig{Namespace: "ns", BrowserStartTimeout: 30 * time.Second})

	req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil)
	rw := httptest.NewRecorder()

	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.WebDriverNewSession(rw, req)
	}()

	waitForCreated(t, client, 1)
	svc.Shutdown()

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("shutdown took %v, want well under the 30s start timeout", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("create was not stopped by Shutdown")
	}

	if deleted := client.deletedNames(); len(deleted) != 1 {
		t.Fatalf("expected the in-flight browser to be cleaned up on shutdown, got %v", deleted)
	}
	if rw.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for a shutdown-terminated create, got %d", rw.Code)
	}
}

func waitForCreated(t *testing.T, c *lifecycleClient, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(c.createdNames()) >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("browser was never created (want %d)", want)
}

func failedBrowser(message string) *browserv1.Browser {
	return &browserv1.Browser{
		Status: browserv1.BrowserStatus{
			Phase:   "Failed",
			Message: message,
		},
	}
}

func TestStartupTimeoutCleansUpBrowser(t *testing.T) {
	client := &lifecycleClient{stream: newLifecycleStream()}
	svc := NewService(client, ServiceConfig{Namespace: "ns", BrowserStartTimeout: 50 * time.Millisecond})
	req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil)
	rw := httptest.NewRecorder()

	svc.WebDriverNewSession(rw, req)

	if rw.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500 for a startup timeout, got %d", rw.Code)
	}
	if deleted := client.deletedNames(); len(deleted) != 1 {
		t.Fatalf("expected the timed-out browser to be cleaned up, got %v", deleted)
	}
}

func TestSuccessfulCreateIsNotCleanedUp(t *testing.T) {
	client := &lifecycleClient{stream: runningStream("127.0.0.1")}
	svc := NewService(client, ServiceConfig{Namespace: "ns", SidecarPort: "4444", BrowserStartTimeout: time.Second})

	setTestTransport(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return response(http.StatusOK, `{"value":{"sessionId":"orig"}}`), nil
	}))

	req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil)
	rw := httptest.NewRecorder()
	svc.WebDriverNewSession(rw, req)

	if rw.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rw.Code, rw.Body.String())
	}
	if deleted := client.deletedNames(); len(deleted) != 0 {
		t.Fatalf("a successful create must keep its browser, but %v were deleted", deleted)
	}
}
