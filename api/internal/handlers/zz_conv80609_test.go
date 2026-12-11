package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/torrin-app/torrin/api/internal/middleware"
	"github.com/torrin-app/torrin/shared/auth"
	"github.com/torrin-app/torrin/shared/events"
	"github.com/torrin-app/torrin/shared/jobs"
	"github.com/torrin-app/torrin/shared/plans"
	"github.com/torrin-app/torrin/shared/usenet/nzb"
)

// TestConv80609_GrabConvergenceLoad reproduces the A7 scenario: 50 concurrent
// grabs, 20 of them the same NZB/content. Exactly one account row per content
// hash exists, active rows never exceed the plan concurrency, duplicate
// requests return the canonical id, and grab latency stays within the SLO.
func TestConv80609_GrabConvergenceLoad(t *testing.T) {
	const userID = "conv80609-user"
	const total, sameCount, distinctCount = 50, 20, 30
	plan := plans.Pro // MaxConcurrent=8, SystemUsenet=true
	repo := newConv80609Repo(1_000_000_000_000)
	pub := &conv80609Pub{}
	srv := conv80609Server(t, repo, pub, 1_000_000_000_000)
	user := &auth.User{ID: userID, PlanID: "pro"}

	sameBody := conv80609NZB("conv80609-same-segment@x")
	sameParsed, err := nzb.ParseBytes(sameBody)
	if err != nil {
		t.Fatal(err)
	}
	sameHash := nzb.Hash(sameParsed)
	distinctBodies := make([][]byte, distinctCount)
	distinctHashes := make(map[string]bool, distinctCount)
	for i := 0; i < distinctCount; i++ {
		body := conv80609NZB(fmt.Sprintf("conv80609-distinct-%02d-segment@x", i))
		p, err := nzb.ParseBytes(body)
		if err != nil {
			t.Fatal(err)
		}
		h := nzb.Hash(p)
		if distinctHashes[h] || conv80609EqualHash(h, sameHash) {
			t.Fatalf("test setup produced colliding hash %s", h)
		}
		distinctHashes[h] = true
		distinctBodies[i] = body
	}

	type result struct {
		status int
		jobID  string
		err    string
		lat    time.Duration
	}
	results := make([]result, total)
	start := make(chan struct{})
	var wg sync.WaitGroup
	begin := time.Now()
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var body []byte
			if i < sameCount {
				body = sameBody
			} else {
				body = distinctBodies[i-sameCount]
			}
			<-start
			r := httptest.NewRequest(http.MethodPost, "/api/jobs/nzb?name=conv", nil)
			w := httptest.NewRecorder()
			t0 := time.Now()
			srv.ingestNZB(w, r, user, plan, body, fmt.Sprintf("conv-%d", i), "", true, "")
			results[i] = result{status: w.Code, lat: time.Since(t0)}
			if w.Code >= 400 {
				results[i].err = w.Body.String()
				return
			}
			var got jobs.Job
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				results[i].err = "bad json: " + err.Error()
				return
			}
			results[i].jobID = got.ID
		}(i)
	}
	close(start)
	wg.Wait()
	wall := time.Since(begin)

	var latencies []time.Duration
	sameIDs := map[string]int{}
	status200, status202 := 0, 0
	for i, res := range results {
		latencies = append(latencies, res.lat)
		if res.err != "" {
			t.Fatalf("request %d failed: status=%d body=%s", i, res.status, res.err)
		}
		switch res.status {
		case http.StatusOK:
			status200++
		case http.StatusAccepted:
			status202++
		default:
			t.Fatalf("request %d unexpected status %d", i, res.status)
		}
		if i < sameCount {
			sameIDs[res.jobID]++
		}
	}
	if len(sameIDs) != 1 {
		t.Fatalf("20 same-content requests returned %d distinct ids: %v", len(sameIDs), sameIDs)
	}
	sameID := ""
	for id := range sameIDs {
		sameID = id
		if sameIDs[id] != sameCount {
			t.Fatalf("canonical same id %s returned %d times, want %d", id, sameIDs[id], sameCount)
		}
	}
	if status200 != sameCount-1 || status202 != total-(sameCount-1) {
		t.Fatalf("status counts: 200=%d 202=%d, want 200=%d 202=%d", status200, status202, sameCount-1, total-(sameCount-1))
	}

	rows := repo.snapshot()
	userRows, hashCount := 0, map[string]int{}
	activeByHash := map[string]int{}
	active, queued := 0, 0
	for _, j := range rows {
		if j.UserID != userID {
			continue
		}
		userRows++
		hashCount[j.InfoHash]++
		if convConsumesSlot(j.Status) {
			active++
			activeByHash[j.InfoHash]++
		}
		if j.Status == jobs.StatusQueued {
			queued++
		}
	}
	if userRows != distinctCount+1 {
		t.Fatalf("account rows=%d, want %d (one per distinct content)", userRows, distinctCount+1)
	}
	if hashCount[sameHash] != 1 {
		t.Fatalf("same content rows=%d, want 1 (ids=%v)", hashCount[sameHash], hashCount)
	}
	for h, n := range hashCount {
		if n > 1 {
			t.Fatalf("hash %s has %d account rows", h, n)
		}
	}
	if active > plan.MaxConcurrent {
		t.Fatalf("active downloads=%d exceed plan concurrency %d", active, plan.MaxConcurrent)
	}
	if active != plan.MaxConcurrent {
		t.Fatalf("active=%d, want exactly plan cap %d (31 contents competing)", active, plan.MaxConcurrent)
	}
	if queued != userRows-active {
		t.Fatalf("queued=%d, want %d", queued, userRows-active)
	}
	for h, n := range activeByHash {
		if n > 1 {
			t.Fatalf("hash %s has %d concurrent active downloads", h, n)
		}
	}
	if assigned := pub.count(events.JobAssigned); assigned != plan.MaxConcurrent {
		t.Fatalf("assign events=%d, want %d physical dispatches", assigned, plan.MaxConcurrent)
	}

	p95 := conv80609Percentile(latencies, 0.95)
	p99 := conv80609Percentile(latencies, 0.99)
	t.Logf("load wall=%s p50=%s p95=%s p99=%s max=%s active=%d queued=%d assigned=%d",
		wall, conv80609Percentile(latencies, 0.50), p95, p99, latencies[len(latencies)-1], active, queued, pub.count(events.JobAssigned))
	if p95 > 800*time.Millisecond {
		t.Fatalf("P95 latency=%s exceeds 800ms", p95)
	}
	if p99 > 2*time.Second {
		t.Fatalf("P99 latency=%s exceeds 2s", p99)
	}

	// The canonical same-content job must be one of the stored rows.
	got, err := repo.Get(context.Background(), sameID)
	if err != nil || got.InfoHash != sameHash {
		t.Fatalf("canonical same job missing: %+v err=%v", got, err)
	}
}

// TestConv80609_DeleteRetryReconcile drives delete and retry through the HTTP
// handlers after the load, then verifies queue counts and budget occupancy are
// derived consistently from the remaining rows with no ghost placeholders.
func TestConv80609_DeleteRetryReconcile(t *testing.T) {
	const userID = "conv80609-recon-user"
	plan := plans.Pro
	repo := newConv80609Repo(1_000_000_000_000)
	pub := &conv80609Pub{}
	srv := conv80609Server(t, repo, pub, 1_000_000_000_000)
	user := &auth.User{ID: userID, PlanID: "pro"}

	// Fill the queue deterministically: 8 active + 12 queued distinct jobs by
	// admitting through the same SlotTracker path the handler uses.
	var activeIDs, queuedIDs []string
	for i := 0; i < 20; i++ {
		body := conv80609NZB(fmt.Sprintf("conv80609-recon-%02d@x", i))
		parsed, err := nzb.ParseBytes(body)
		if err != nil {
			t.Fatal(err)
		}
		job := &jobs.Job{UserID: userID, InfoHash: nzb.Hash(parsed), Name: fmt.Sprintf("r%d", i),
			Source: jobs.SourceUsenet, FileSize: parsed.TotalSize(), Priority: plan.Priority}
		d, err := srv.Slots.Admit(context.Background(), job, plan, true)
		if err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
		if d == jobs.AdmissionAdmitted {
			srv.assign(job)
			activeIDs = append(activeIDs, job.ID)
		} else if d == jobs.AdmissionQueued {
			queuedIDs = append(queuedIDs, job.ID)
		}
	}
	if len(activeIDs) != plan.MaxConcurrent || len(queuedIDs) != 12 {
		t.Fatalf("setup active=%d queued=%d", len(activeIDs), len(queuedIDs))
	}

	callDelete := func(id string) int {
		r := httptest.NewRequest(http.MethodDelete, "/api/jobs/"+id, nil)
		r.SetPathValue("id", id)
		r = r.WithContext(context.WithValue(r.Context(), middleware.UserContextKey, user))
		w := httptest.NewRecorder()
		srv.deleteJob(w, r)
		return w.Code
	}
	if code := callDelete(activeIDs[0]); code != http.StatusOK {
		t.Fatalf("delete active returned %d", code)
	}
	if code := callDelete(queuedIDs[0]); code != http.StatusOK {
		t.Fatalf("delete queued returned %d", code)
	}

	// Mark one remaining queued job failed and retry it through the handler.
	retryID := queuedIDs[1]
	failed, err := repo.Get(context.Background(), retryID)
	if err != nil {
		t.Fatal(err)
	}
	failed.Status = jobs.StatusFailed
	if err := repo.Update(context.Background(), failed); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/jobs/"+retryID+"/retry", nil)
	r.SetPathValue("id", retryID)
	r = r.WithContext(context.WithValue(r.Context(), middleware.UserContextKey, user))
	w := httptest.NewRecorder()
	srv.requeue(w, r, failed, userID, plan)
	if w.Code != http.StatusAccepted && w.Code != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", w.Code, w.Body.String())
	}
	var retried jobs.Job
	if err := json.Unmarshal(w.Body.Bytes(), &retried); err != nil {
		t.Fatal(err)
	}
	if retried.ID != retryID {
		t.Fatalf("retry created a new id %q instead of reusing %q", retried.ID, retryID)
	}

	rows := repo.snapshot()
	wantActive, wantQueued, wantBudget := 0, 0, int64(0)
	activeHash := map[string]int{}
	for _, j := range rows {
		if j.UserID != userID {
			continue
		}
		if convConsumesSlot(j.Status) {
			wantActive++
			activeHash[j.InfoHash]++
		}
		if j.Status == jobs.StatusQueued {
			wantQueued++
		}
		if convBudgetState(j.Status) {
			if j.FileSize > 0 {
				wantBudget += j.FileSize
			} else {
				wantBudget += 5_000_000_000
			}
		}
	}
	gotActive, _ := repo.DownloadingCount(context.Background(), userID)
	gotQueued, _ := repo.QueuedCount(context.Background(), userID)
	gotBudget, _ := repo.BudgetUsed(context.Background())
	if gotActive != wantActive || gotQueued != wantQueued || gotBudget != wantBudget {
		t.Fatalf("reconcile mismatch: counts active %d/%d queued %d/%d budget %d/%d",
			gotActive, wantActive, gotQueued, wantQueued, gotBudget, wantBudget)
	}
	for h, n := range activeHash {
		if n > 1 {
			t.Fatalf("hash %s has %d active rows after delete/retry", h, n)
		}
	}
	if _, err := repo.Get(context.Background(), activeIDs[0]); !conv80609IsNotFound(err) {
		t.Fatalf("deleted active row still present: %v", err)
	}
	if _, err := repo.Get(context.Background(), queuedIDs[0]); !conv80609IsNotFound(err) {
		t.Fatalf("deleted queued row still present: %v", err)
	}
	// The deleted active job's cancellation event must have been published;
	// the deleted queued job must not dispatch a cancellation for no runner.
	if n := pub.count(events.JobDeleted); n != 1 {
		t.Fatalf("JobDeleted events=%d, want exactly 1 (active deletion)", n)
	}
}

func conv80609IsNotFound(err error) bool {
	return err != nil && err == jobs.ErrNotFound
}
