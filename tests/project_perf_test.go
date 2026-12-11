package controllers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/kossiitkgp/kwoc-backend/v2/controllers"
	"github.com/kossiitkgp/kwoc-backend/v2/models"
	"github.com/kossiitkgp/kwoc-backend/v2/server"
	"github.com/kossiitkgp/kwoc-backend/v2/utils"
)

// Performance and lifecycle acceptance tests. They are skipped unless
// RUN_PERF_TESTS=true so the default test suite stays quick; run them with:
//
//	RUN_PERF_TESTS=true go test ./tests/ -run TestPerf -p 1 -v
func perfEnabled() bool {
	return os.Getenv("RUN_PERF_TESTS") == "true"
}

// percentile returns the p-th percentile (0-100) of an ascending-sorted slice.
func percentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1) * p / 100.0)
	return sorted[idx]
}

func sortDurations(d []time.Duration) {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
}

// TestPerfPublicListLatency seeds 200 approved + 50 pending projects and
// hammers the public list endpoint with 50 concurrent callers, asserting
// P95 <= 200ms and P99 <= 400ms and that only approved projects are returned.
func TestPerfPublicListLatency(t *testing.T) {
	if !perfEnabled() {
		t.Skip("set RUN_PERF_TESTS=true to run performance tests")
	}

	db := setTestDB()
	defer unsetTestDB(db)

	mentor := models.Mentor{Username: getTestUsername()}
	if err := db.Table("mentors").Create(&mentor).Error; err != nil {
		t.Fatalf("seed mentor: %v", err)
	}

	seed := func(count int, approved bool) {
		rows := make([]models.Project, 0, count)
		for i := 0; i < count; i++ {
			state := models.ProjectStatePending
			if approved {
				state = models.ProjectStateApproved
			}
			rows = append(rows, models.Project{
				Name:          fmt.Sprintf("perf-%t-%d", approved, rand.Int()),
				Description:   "performance seed project",
				Tags:          "go,perf",
				RepoLink:      fmt.Sprintf("https://perf.example.com/%t/%d/%d", approved, rand.Int(), i),
				CommChannel:   "channel",
				ReadmeLink:    "readme",
				ProjectStatus: approved,
				State:         state,
				MentorId:      int32(mentor.ID),
			})
		}
		if err := db.Table("projects").Create(&rows).Error; err != nil {
			t.Fatalf("seed projects: %v", err)
		}
	}

	seed(200, true)
	seed(50, false)

	const calls = 200
	const concurrency = 50
	router := server.NewRouter(db, true)
	ts := httptest.NewServer(router)
	defer ts.Close()

	client := ts.Client()
	latencies := make([]time.Duration, 0, calls)
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, concurrency)

	start := time.Now()
	for i := 0; i < calls; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			reqStart := time.Now()
			res, err := client.Get(ts.URL + "/project/")
			elapsed := time.Since(reqStart)
			if err != nil {
				t.Errorf("public list request failed: %v", err)
				return
			}
			defer res.Body.Close()

			if res.StatusCode != http.StatusOK {
				t.Errorf("expected 200, got %d", res.StatusCode)
				return
			}

			var list []controllers.Project
			if err := json.NewDecoder(res.Body).Decode(&list); err != nil {
				t.Errorf("decode: %v", err)
				return
			}
			if len(list) != 200 {
				t.Errorf("expected 200 public projects, got %d", len(list))
				return
			}

			mu.Lock()
			latencies = append(latencies, elapsed)
			mu.Unlock()
		}()
	}
	wg.Wait()
	totalElapsed := time.Since(start)

	sortDurations(latencies)
	p95 := percentile(latencies, 95)
	p99 := percentile(latencies, 99)

	t.Logf("public list: calls=%d concurrency=%d total=%s p95=%s p99=%s max=%s",
		len(latencies), concurrency, totalElapsed, p95, p99, latencies[len(latencies)-1])

	if p95 > 200*time.Millisecond {
		t.Errorf("public list P95 %s exceeds 200ms", p95)
	}
	if p99 > 400*time.Millisecond {
		t.Errorf("public list P99 %s exceeds 400ms", p99)
	}
}

// TestPerfConcurrentRegistration fires 100 concurrent registrations for the
// same repo link and asserts: exactly one live row, one success, 99 conflicts,
// and P95 latency <= 300ms.
func TestPerfConcurrentRegistration(t *testing.T) {
	if !perfEnabled() {
		t.Skip("set RUN_PERF_TESTS=true to run performance tests")
	}

	db := setTestDB()
	defer unsetTestDB(db)

	setTestJwtSecretKey()
	defer unsetTestJwtSecretKey()

	mentorUsername := getTestUsername()
	mentorJwt, _ := utils.GenerateLoginJwtString(utils.LoginJwtFields{Username: mentorUsername})
	if err := db.Table("mentors").Create(&models.Mentor{Username: mentorUsername}).Error; err != nil {
		t.Fatalf("seed mentor: %v", err)
	}

	repoLink := fmt.Sprintf("https://perf-conflict.example.com/%d", rand.Int())
	const concurrency = 100

	router := server.NewRouter(db, true)
	ts := httptest.NewServer(router)
	defer ts.Close()
	client := ts.Client()

	latencies := make([]time.Duration, 0, concurrency)
	var success, conflict, other int
	var mu sync.Mutex
	var wg sync.WaitGroup

	start := time.Now()
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fields := controllers.RegisterProjectReqFields{
				Name:           "perf concurrent",
				Description:    "x",
				Tags:           []string{"go"},
				MentorUsername: mentorUsername,
				RepoLink:       repoLink,
				CommChannel:    "c",
				ReadmeLink:     "r",
			}
			body, _ := json.Marshal(fields)
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/project/", bytes.NewReader(body))
			req.Header.Add("Bearer", mentorJwt)

			reqStart := time.Now()
			res, err := client.Do(req)
			elapsed := time.Since(reqStart)
			if err != nil {
				t.Errorf("registration request failed: %v", err)
				return
			}
			res.Body.Close()

			mu.Lock()
			defer mu.Unlock()
			latencies = append(latencies, elapsed)
			switch res.StatusCode {
			case http.StatusOK:
				success++
			case http.StatusConflict:
				conflict++
			default:
				other++
			}
		}()
	}
	wg.Wait()
	totalElapsed := time.Since(start)

	var liveRows int64
	if err := db.Table("projects").Where("repo_link = ? AND deleted_at IS NULL", repoLink).Count(&liveRows).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}

	sortDurations(latencies)
	p95 := percentile(latencies, 95)
	t.Logf("registration: concurrency=%d total=%s p95=%s success=%d conflict=%d other=%d liveRows=%d",
		concurrency, totalElapsed, p95, success, conflict, other, liveRows)

	if liveRows != 1 {
		t.Errorf("expected exactly 1 live row, got %d", liveRows)
	}
	if success != 1 {
		t.Errorf("expected 1 success, got %d", success)
	}
	if conflict != concurrency-1 {
		t.Errorf("expected %d conflicts, got %d", concurrency-1, conflict)
	}
	if other != 0 {
		t.Errorf("unexpected status codes: %d", other)
	}
	if p95 > 300*time.Millisecond {
		t.Errorf("conflict-detection P95 %s exceeds 300ms", p95)
	}
}

// TestGracefulShutdown verifies the shutdown path used by cmd/backend.go:
// after Shutdown is called new connections are refused while an in-flight
// request is allowed to complete, all within the five-second budget.
func TestGracefulShutdown(t *testing.T) {
	if !perfEnabled() {
		t.Skip("set RUN_PERF_TESTS=true to run performance tests")
	}

	db := setTestDB()
	defer unsetTestDB(db)

	router := server.NewRouter(db, true)

	// A handler that stays in-flight until released, simulating a busy request.
	release := make(chan struct{})
	handlerDone := make(chan struct{})
	mux := http.NewServeMux()
	mux.Handle("/", router)
	mux.HandleFunc("/slow/", func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
		close(handlerDone)
	})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(listener) }()

	baseURL := "http://" + listener.Addr().String()

	// Start the slow in-flight request.
	inFlightDone := make(chan struct{})
	go func() {
		res, err := http.Get(baseURL + "/slow/")
		if err == nil {
			res.Body.Close()
		}
		close(inFlightDone)
	}()

	// Give the slow request time to connect.
	time.Sleep(200 * time.Millisecond)

	// Begin shutdown in the background: it closes the listener immediately and
	// then waits for in-flight handlers (the slow request) to finish.
	shutdownStart := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdownComplete := make(chan error, 1)
	go func() { shutdownComplete <- srv.Shutdown(ctx) }()

	// The listener is closed as soon as Shutdown begins, so new connections
	// must be refused even while the slow request is still in flight.
	deadline := time.Now().Add(2 * time.Second)
	refused := false
	for time.Now().Before(deadline) {
		if _, err := http.Get(baseURL + "/healthcheck/ping/"); err != nil {
			refused = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !refused {
		t.Errorf("server accepted a new connection after shutdown began")
	}

	// Release the in-flight request so shutdown can drain it.
	close(release)
	select {
	case <-inFlightDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("in-flight request did not complete after release")
	}
	<-handlerDone

	select {
	case shutdownErr := <-shutdownComplete:
		if shutdownErr != nil {
			t.Fatalf("shutdown returned error: %v", shutdownErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("shutdown did not complete within the budget")
	}

	shutdownElapsed := time.Since(shutdownStart)
	if shutdownElapsed > 5*time.Second {
		t.Errorf("shutdown took %s, exceeding the 5s budget", shutdownElapsed)
	}
	t.Logf("graceful shutdown completed in %s with in-flight request drained", shutdownElapsed)
}
