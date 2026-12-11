package upstream

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
)

// RecordedRequest is a snapshot of one request received by MockUpstream.
type RecordedRequest struct {
	Method   string
	Path     string
	RawQuery string
	Headers  http.Header
}

// MockUpstream is a concurrency-safe local HIBP stand-in. It records every
// request and delegates response generation to a caller-supplied handler.
// It is used by the package tests and the cmd/acceptance reproducibility
// driver, and is exported so external test harnesses can reuse it.
type MockUpstream struct {
	// Server is the underlying httptest server; its URL is the mock base.
	Server *httptest.Server

	mu       sync.Mutex
	requests []RecordedRequest

	// Handler produces responses. It may inspect r and block on
	// r.Context().Done() to simulate cancellation-aware slow upstreams.
	Handler http.HandlerFunc
}

// NewMockUpstream starts a mock server backed by handler. The handler may be
// nil; in that case every request gets a 200 empty JSON array.
func NewMockUpstream(handler http.HandlerFunc) *MockUpstream {
	m := &MockUpstream{Handler: handler}
	m.Server = httptest.NewServer(http.HandlerFunc(m.serve))
	return m
}

// URL returns the mock server base URL (no trailing slash).
func (m *MockUpstream) URL() string { return m.Server.URL }

// Close shuts the mock server down.
func (m *MockUpstream) Close() { m.Server.Close() }

func (m *MockUpstream) serve(w http.ResponseWriter, r *http.Request) {
	rec := RecordedRequest{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Headers:  r.Header.Clone(),
	}
	m.mu.Lock()
	m.requests = append(m.requests, rec)
	h := m.Handler
	m.mu.Unlock()

	if h == nil {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
		return
	}
	h(w, r)
}

// Requests returns a copy of all recorded requests in arrival order.
func (m *MockUpstream) Requests() []RecordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RecordedRequest, len(m.requests))
	copy(out, m.requests)
	return out
}

// RequestCount returns the total number of requests received.
func (m *MockUpstream) RequestCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.requests)
}

// PathCount returns how many recorded requests have exactly path.
func (m *MockUpstream) PathCount(path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.requests {
		if r.Path == path {
			n++
		}
	}
	return n
}

// WriteJSON is a helper for mock handlers that encodes v as JSON.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteString is a helper for mock handlers writing a raw body.
func WriteString(w http.ResponseWriter, status int, contentType, body string, headers map[string]string) {
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
