package service

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	browserv1 "github.com/alcounit/browser-controller/apis/browser/v1"
	browserclient "github.com/alcounit/browser-service/pkg/client/browser"
	"github.com/alcounit/browser-service/pkg/event"
)

func currentHeap() uint64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return ms.HeapAlloc
}

// delayedClient returns a stream that emits a Running event after readyDelay,
// modelling a cluster that takes a fixed time to bring a browser pod up.
type delayedClient struct {
	readyDelay time.Duration
	mu         sync.Mutex
	deleted    []string
}

func (c *delayedClient) Create(ctx context.Context, namespace string, browser *browserv1.Browser) (*browserv1.Browser, error) {
	return browser, nil
}

func (c *delayedClient) Get(ctx context.Context, namespace, name string) (*browserv1.Browser, error) {
	return nil, nil
}

func (c *delayedClient) List(ctx context.Context, namespace string) ([]*browserv1.Browser, error) {
	return nil, nil
}

func (c *delayedClient) Delete(ctx context.Context, namespace, name string) error {
	c.mu.Lock()
	c.deleted = append(c.deleted, name)
	c.mu.Unlock()
	return nil
}

func (c *delayedClient) Events(ctx context.Context, namespace string, opts ...event.EventsOption) (browserclient.EventStream, error) {
	return delayedStream(c.readyDelay), nil
}

func delayedStream(delay time.Duration) browserclient.EventStream {
	s := newLifecycleStream()
	go func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
			select {
			case s.events <- &event.BrowserEvent{Browser: runningBrowser("127.0.0.1")}:
			case <-time.After(delay + time.Second):
			}
		}
	}()
	return s
}

func TestConcurrentCreateLatencyBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("latency budget test runs a real concurrency sweep")
	}

	const (
		requests = 50
		delay    = 200 * time.Millisecond
	)

	latencies := make([]time.Duration, 0, requests)
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return response(http.StatusOK, `{"value":{"sessionId":"orig"}}`), nil
	})
	setTestTransport(t, rt)

	start := time.Now()
	wg.Add(requests)
	for i := 0; i < requests; i++ {
		go func() {
			defer wg.Done()
			client := &delayedClient{readyDelay: delay}
			svc := NewService(client, ServiceConfig{
				Namespace:           "ns",
				SidecarPort:         "4444",
				BrowserStartTimeout: 5 * time.Second,
			})
			req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil)
			rw := httptest.NewRecorder()

			begin := time.Now()
			svc.WebDriverNewSession(rw, req)
			elapsed := time.Since(begin)
			if rw.Code != http.StatusOK {
				t.Errorf("expected status 200, got %d: %s", rw.Code, rw.Body.String())
				return
			}
			mu.Lock()
			latencies = append(latencies, elapsed)
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(latencies) != requests {
		t.Fatalf("expected %d successful creates, got %d", requests, len(latencies))
	}

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p95 := percentile(latencies, 0.95)
	p99 := percentile(latencies, 0.99)

	if p95 > 1500*time.Millisecond {
		t.Fatalf("P95 create latency = %v, budget is 1.5s (total sweep %v)", p95, time.Since(start))
	}
	if p99 > 3*time.Second {
		t.Fatalf("P99 create latency = %v, budget is 3s (total sweep %v)", p99, time.Since(start))
	}
}

func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p)
	return sorted[idx]
}

// TestCreateCancelMemoryGrowth runs repeated create-then-cancel cycles and
// samples the live heap, asserting that a cancelled create does not accumulate
// retained state (goroutines, streams, response buffers) across iterations.
func TestCreateCancelMemoryGrowth(t *testing.T) {
	if testing.Short() {
		t.Skip("memory growth test runs 200 create-cancel cycles")
	}

	const (
		cycles = 200
		budget = 32 << 20 // 32 MiB
	)

	client := &lifecycleClient{stream: newLifecycleStream()}
	svc := NewService(client, ServiceConfig{Namespace: "ns", BrowserStartTimeout: 30 * time.Second})

	runCycle := func() {
		stream := newLifecycleStream()
		client.mu.Lock()
		client.stream = stream
		client.mu.Unlock()

		ctx, cancel := context.WithCancel(context.Background())
		req := newRequestWithParams(http.MethodPost, "/wd/hub/session", bytes.NewBufferString(validCapsBody()), nil).WithContext(ctx)
		rw := httptest.NewRecorder()

		done := make(chan struct{})
		go func() {
			defer close(done)
			svc.WebDriverNewSession(rw, req)
		}()

		waitForCreated(t, client, 1)
		cancel()
		<-done
		client.mu.Lock()
		client.created = nil
		client.deleted = nil
		client.mu.Unlock()
	}

	// Warm up so the baseline includes lazily initialised package state.
	for i := 0; i < 10; i++ {
		runCycle()
	}
	runtime.GC()
	baseline := currentHeap()

	for i := 0; i < cycles; i++ {
		runCycle()
	}

	runtime.GC()
	after := currentHeap()

	growth := int64(after) - int64(baseline)
	if growth > budget {
		t.Fatalf("heap grew by %d bytes across %d create-cancel cycles, budget is %d bytes", growth, cycles, budget)
	}
}
