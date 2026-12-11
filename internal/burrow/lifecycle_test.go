package burrow

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLifecycleRejectsNewRequestsWhenDraining(t *testing.T) {
	b, _, _ := testServer(t, "sqlite")
	b.Shutdown()

	r := httptest.NewRequest("GET", "/api/v1/me", nil)
	w := httptest.NewRecorder()
	b.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("draining server accepted new request: %d", w.Code)
	}
	if !containsBody(w, "shutting_down") {
		t.Fatalf("draining response must be recognizable, got %s", w.Body.String())
	}
	// Readiness reflects the drain so load balancers stop routing traffic.
	r = httptest.NewRequest("GET", "/readyz", nil)
	w = httptest.NewRecorder()
	b.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable || !containsBody(w, "shutting_down") {
		t.Fatalf("readyz during drain = %d %s", w.Code, w.Body.String())
	}
	// Liveness stays available for orchestration probes.
	r = httptest.NewRequest("GET", "/healthz", nil)
	w = httptest.NewRecorder()
	b.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("healthz during drain = %d", w.Code)
	}
}

func TestLifecycleShutdownIsBoundedAndIdempotent(t *testing.T) {
	l := newLifecycle()
	release, ok := l.begin()
	if !ok {
		t.Fatal("request rejected before shutdown")
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		release()
	}()
	start := time.Now()
	done := make(chan struct{})
	go func() {
		l.Shutdown()
		close(done)
	}()
	// A second Shutdown must not panic or deadlock.
	go l.Shutdown()
	<-done
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown did not wait for in-flight work promptly: %s", elapsed)
	}
	if _, ok := l.begin(); ok {
		t.Fatal("new work admitted after shutdown")
	}
}

func TestLifecycleDrainsWithinTimeout(t *testing.T) {
	l := newLifecycle()
	if _, ok := l.begin(); !ok {
		t.Fatal("request rejected before shutdown")
	}
	start := time.Now()
	l.Shutdown()
	if elapsed := time.Since(start); elapsed < DrainTimeout-time.Second {
		t.Fatalf("shutdown returned before the drain window elapsed: %s", elapsed)
	}
	if elapsed := time.Since(start); elapsed > DrainTimeout+2*time.Second {
		t.Fatalf("shutdown exceeded the drain window: %s", elapsed)
	}
}

func containsBody(w *httptest.ResponseRecorder, code string) bool {
	return strings.Contains(w.Body.String(), code)
}
