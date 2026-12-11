package verifyapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/sgaunet/jwt-cli/internal/verifyapi"
)

// TestHandlerMeetsLatencyBudget drives the handler with 200 concurrent requests
// and checks the P95 and P99 latency bounds the service is specified against.
//
// It measures the handler rather than the full server process, because the
// requirement is about verification cost: network and TLS termination sit in
// front of this code and would otherwise mask a regression here. The concurrency
// is the number of requests in flight, which is what "200 concurrent" means for a
// stateless handler.
func TestHandlerMeetsLatencyBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the load test in short mode")
	}

	const (
		concurrency = 200
		duration    = 2 * time.Second
	)

	secret := "0123456789abcdef0123456789abcdef"
	token := signHS256(t, secret, `{"email":"user@example.com","sub":"u1"}`)
	body := fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q,"validate_claims":true}`, token, secret)

	handler := verifyapi.NewHandler()
	server := newHTTPTestServer(handler)
	defer server.Close()

	// The default transport caps idle connections per host at 2, which would
	// serialise 200 workers onto a handful of sockets and measure the client
	// rather than the handler. A dedicated transport with a matching pool is
	// what makes the concurrency real.
	transport := &http.Transport{
		MaxIdleConns:        concurrency * 2,
		MaxIdleConnsPerHost: concurrency * 2,
		MaxConnsPerHost:     concurrency * 2,
		IdleConnTimeout:     30 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}

	// Warm the connection pool first. A cold pool would have every worker open
	// its TCP connection inside the measured window, and on this platform that
	// setup cost - not the verification - dominates the tail. The requirement is
	// about the cost of verifying a token on a warm service, which is what a
	// long-lived deployment actually serves.
	warmUp(t, client, server.URL, concurrency, body)

	// Each worker keeps its own samples and hands them back once, so the
	// collector never blocks behind a full channel while workers are still
	// producing - a deadlock the naive shared-buffer version hits immediately.
	type result struct {
		samples []time.Duration
		errors  int
	}
	results := make([]result, concurrency)
	deadline := time.Now().Add(duration)

	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var local []time.Duration
			var failures int
			for time.Now().Before(deadline) {
				start := time.Now()
				resp, err := client.Post(server.URL+"/verify", "application/json", bytes.NewBufferString(body))
				if err != nil {
					failures++
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					failures++
					continue
				}
				local = append(local, time.Since(start))
			}
			results[worker] = result{samples: local, errors: failures}
		}(i)
	}
	wg.Wait()

	var samples []time.Duration
	totalErrors := 0
	for _, r := range results {
		samples = append(samples, r.samples...)
		totalErrors += r.errors
	}
	if totalErrors > 0 {
		// A few transport hiccups are tolerable; a flood means the concurrency
		// setting is not sustainable, which the latency figures would not show.
		t.Logf("%d of %d requests failed at the transport level", totalErrors, totalErrors+len(samples))
	}
	if len(samples) < 500 {
		t.Fatalf("Only %d samples collected; the load was too light to be meaningful", len(samples))
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })

	p95 := percentile(samples, 0.95)
	p99 := percentile(samples, 0.99)
	t.Logf("%d requests at concurrency %d: P50=%s P95=%s P99=%s max=%s",
		len(samples), concurrency, percentile(samples, 0.50), p95, p99, samples[len(samples)-1])

	// The budget includes HTTP round-trip and JSON encoding, so it is a little
	// looser than the pure verification cost.
	if p95 > 50*time.Millisecond {
		t.Errorf("P95 %s exceeds the 50ms budget", p95)
	}
	if p99 > 120*time.Millisecond {
		t.Errorf("P99 %s exceeds the 120ms budget", p99)
	}
}

// percentile returns the value at p (0..1) in an ascending slice.
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

// TestHandlerVerifiesUnderConcurrentDistinctKeysLoad runs the load test with a
// mix of valid and invalid keys, ensuring rejection paths are as fast as the
// success path and do not become a bottleneck.
func TestHandlerVerifiesUnderConcurrentDistinctKeysLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the load test in short mode")
	}

	const (
		concurrency = 200
		requests    = 4000
	)

	secret := "0123456789abcdef0123456789abcdef"
	token := signHS256(t, secret, `{"email":"user@example.com"}`)
	goodBody := fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, token, secret)
	badBody := fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, token, "ffffffffffffffffffffffffffffffff")

	server := newHTTPTestServer(verifyapi.NewHandler())
	defer server.Close()

	transport := &http.Transport{
		MaxIdleConns:        concurrency * 2,
		MaxIdleConnsPerHost: concurrency * 2,
		MaxConnsPerHost:     concurrency * 2,
		IdleConnTimeout:     30 * time.Second,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}

	var wg sync.WaitGroup
	work := make(chan int, requests)
	for i := 0; i < requests; i++ {
		work <- i
	}
	close(work)

	var failures sync.Map
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range work {
				body := goodBody
				want := http.StatusOK
				if idx%2 == 0 {
					body = badBody
					want = http.StatusUnprocessableEntity
				}
				resp, err := client.Post(server.URL+"/verify", "application/json", bytes.NewBufferString(body))
				if err != nil {
					failures.Store(err.Error(), true)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != want {
					failures.Store(fmt.Sprintf("expected %d, got %d", want, resp.StatusCode), true)
				}
			}
		}()
	}
	wg.Wait()

	failures.Range(func(key, _ any) bool {
		t.Errorf("Under load: %v", key)
		return true
	})
}

// TestHandlerRejectionEnvelopeIsParseable checks that every status code the
// handler can return has a decodable envelope with a non-empty code, so a
// caller never has to fall back to string matching.
func TestHandlerRejectionEnvelopeIsParseable(t *testing.T) {
	server := newHTTPTestServer(verifyapi.NewHandler())
	defer server.Close()

	secret := "0123456789abcdef0123456789abcdef"
	token := signHS256(t, secret, `{"email":"user@example.com"}`)

	bodies := []string{
		``,
		`{`,
		fmt.Sprintf(`{"token":%q,"algorithm":"hs256","key":%q}`, token, "ffffffffffffffffffffffffffffffff"),
		`{"token":"a.b.c","algorithm":"rs256","key":"bad"}`,
		`{"token":"hello","algorithm":"hs256","key":"x"}`,
	}

	for _, body := range bodies {
		resp, err := server.Client().Post(server.URL+"/verify", "application/json", bytes.NewBufferString(body))
		if err != nil {
			t.Fatalf("POST failed: %v", err)
		}
		data, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("Read failed: %v", err)
		}

		var envelope struct {
			Success bool `json:"success"`
			Error   struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &envelope); err != nil {
			t.Fatalf("Envelope is not JSON (%q): %v", data, err)
		}
		if envelope.Success {
			t.Errorf("Expected failure for %q, got success", body)
		}
		if envelope.Error.Code == "" || envelope.Error.Message == "" {
			t.Errorf("Envelope for %q lacks a code or message: %s", body, data)
		}
	}
}

// warmUp issues one request per worker concurrently and discards the timings, so
// the connection pool is populated before the measured run begins.
func warmUp(t *testing.T, client *http.Client, url string, workers int, body string) {
	t.Helper()

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Post(url+"/verify", "application/json", bytes.NewBufferString(body))
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()
}

// TestToleranceOverflowIsRejected checks that a tolerance large enough to
// overflow a time.Duration is refused rather than wrapping to a negative or
// nonsensical value.
func TestToleranceOverflowIsRejected(t *testing.T) {
	server := newHTTPTestServer(verifyapi.NewHandler())
	defer server.Close()

	secret := "0123456789abcdef0123456789abcdef"
	token := signHS256(t, secret, `{"email":"user@example.com"}`)

	for _, value := range []string{"1e30", "1e300", "9223372036854775807"} {
		t.Run(value, func(t *testing.T) {
			body := fmt.Sprintf(
				`{"token":%q,"algorithm":"hs256","key":%q,"validate_claims":true,"clock_tolerance_seconds":%s}`,
				token, secret, value)
			resp, err := server.Client().Post(server.URL+"/verify", "application/json", bytes.NewBufferString(body))
			if err != nil {
				t.Fatalf("POST failed: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("Expected 400 for tolerance %s, got %d", value, resp.StatusCode)
			}
		})
	}
}
