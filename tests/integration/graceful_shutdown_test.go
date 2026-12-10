//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"gorm.io/gorm"

	"github.com/arixbit/ginblade/config"
	app "github.com/arixbit/ginblade/internal"
	"github.com/arixbit/ginblade/internal/bootstrap"
	"github.com/arixbit/ginblade/internal/model"
	"github.com/arixbit/ginblade/internal/outbox"
	"github.com/arixbit/ginblade/internal/taskqueue"
	"github.com/arixbit/ginblade/pkg/cache"
	"github.com/arixbit/ginblade/pkg/database"
)

// freePort asks the OS for an unused TCP port for the in-process server.
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

type productionHarness struct {
	server    *app.Server
	inspector *asynq.Inspector
	db        *gorm.DB
	cleanup   func()
}

// newProductionServer builds a real app.Server with the same composition as
// cmd/api (registry, outbox relay, Redis locker) against external Postgres and
// Redis, so the actual graceful-shutdown code path is exercised.
func newProductionServer(t *testing.T) productionHarness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	gormDB := newIsolatedPostgresProductionPool(t, ctx)
	dbManager := database.NewTestManager(gormDB)

	redisAddr := requireEnv(t, "TEST_REDIS_ADDR")
	password := os.Getenv("TEST_REDIS_PASSWORD")
	cacheClient, err := cache.NewClient(cache.RedisConfig{
		Addr:     redisAddr,
		Password: password,
		DB:       requireIntEnv(t, "TEST_REDIS_CACHE_DB"),
	})
	if err != nil {
		t.Fatalf("cache client: %v", err)
	}
	redisOpt := asynq.RedisClientOpt{Addr: redisAddr, Password: password, DB: requireIntEnv(t, "TEST_REDIS_QUEUE_DB")}
	asynqClient := asynq.NewClient(redisOpt)
	inspector := asynq.NewInspector(redisOpt)

	reg := &bootstrap.Registry{
		Cfg: &config.Config{
			Server: config.ServerConfig{
				Port:           freePort(t),
				GinMode:        "release",
				RequestTimeout: 30 * time.Second,
				ReadTimeout:    60 * time.Second,
				WriteTimeout:   60 * time.Second,
				IdleTimeout:    120 * time.Second,
			},
		},
		DB:    dbManager,
		Cache: cacheClient,
		Queue: taskqueue.NewQueue(asynqClient),
	}
	server, err := app.NewServer(reg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	return productionHarness{
		server:    server,
		inspector: inspector,
		db:        dbManager.DB(),
		cleanup: func() {
			_ = inspector.Close()
			_ = asynqClient.Close()
			_ = cacheClient.Close()
		},
	}
}

// TestGracefulShutdownDrainsInFlightUnder10s starts a real production server,
// fires a burst of enqueue requests, then triggers Shutdown with the same 10s
// budget the binary uses. Every accepted request must resolve inside the
// window and no orphaned state may remain: examples and outbox rows stay 1:1
// and every enqueued row has a corresponding asynq task.
func TestGracefulShutdownDrainsInFlightUnder10s(t *testing.T) {
	h := newProductionServer(t)
	defer h.cleanup()

	errCh := make(chan error, 1)
	go func() { errCh <- h.server.Run() }()

	base := "http://" + h.server.HTTP.Addr
	waitForHealth(t, base)

	const inFlight = 30
	var wg sync.WaitGroup
	results := make([]int, inFlight) // HTTP status codes; 0 = transport failure
	startGate := make(chan struct{})
	for i := 0; i < inFlight; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-startGate
			name := fmt.Sprintf("shutdown-burst-%d-%d", i, time.Now().UnixNano())
			body, _ := json.Marshal(map[string]string{"name": name})
			req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/examples/tasks", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				results[i] = 0 // transport failure during shutdown is acceptable
				return
			}
			results[i] = resp.StatusCode
			_ = resp.Body.Close()
		}(i)
	}
	close(startGate)

	// Let the burst become in-flight, then shut down with the 10s budget.
	time.Sleep(50 * time.Millisecond)
	shutdownStart := time.Now()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := h.server.Shutdown(shutdownCtx)
	cancel()
	if elapsed := time.Since(shutdownStart); elapsed > 10*time.Second {
		t.Fatalf("shutdown took %s, budget 10s", elapsed)
	} else {
		t.Logf("graceful shutdown completed in %s", elapsed)
	}
	if err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}

	// Every in-flight request must resolve; none may be left hanging.
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight requests did not finish during graceful shutdown")
	}
	if runErr := <-errCh; runErr != nil {
		t.Fatalf("server Run: %v", runErr)
	}

	okCount := 0
	for _, code := range results {
		if code == http.StatusOK {
			okCount++
		}
	}
	t.Logf("%d/%d in-flight requests returned 200; others failed explicitly during shutdown", okCount, inFlight)

	assertNoOrphanedState(t, h)
}

// assertNoOrphanedState verifies the consistency invariants after shutdown:
// examples and outbox rows are 1:1, no example lacks an outbox row (no
// record-without-task), and every enqueued row has a real asynq task.
func assertNoOrphanedState(t *testing.T, h productionHarness) {
	t.Helper()

	var exampleCount, outboxCount int64
	if err := h.db.Model(&model.Example{}).Count(&exampleCount).Error; err != nil {
		t.Fatalf("count examples: %v", err)
	}
	if err := h.db.Model(&model.ExampleTask{}).Count(&outboxCount).Error; err != nil {
		t.Fatalf("count outbox rows: %v", err)
	}
	if exampleCount != outboxCount {
		t.Fatalf("orphaned state: examples=%d outbox=%d must match 1:1", exampleCount, outboxCount)
	}

	var orphanExamples int64
	if err := h.db.Model(&model.Example{}).
		Where("NOT EXISTS (SELECT 1 FROM example_tasks et WHERE et.example_id = examples.id)").
		Count(&orphanExamples).Error; err != nil {
		t.Fatalf("detect record-without-task: %v", err)
	}
	if orphanExamples != 0 {
		t.Fatalf("found %d examples without an outbox/task row", orphanExamples)
	}

	var enqueuedRows []model.ExampleTask
	if err := h.db.Where("status = ?", model.OutboxStatusEnqueued).Find(&enqueuedRows).Error; err != nil {
		t.Fatalf("load enqueued rows: %v", err)
	}
	for _, row := range enqueuedRows {
		taskID := outbox.DeterministicTaskID(&row)
		if _, err := h.inspector.GetTaskInfo(exampleTaskQueue, taskID); err != nil {
			t.Fatalf("enqueued outbox row %d has no asynq task %q: %v", row.ID, taskID, err)
		}
	}
	t.Logf("verified %d enqueued rows each have a real queue task", len(enqueuedRows))
}

func waitForHealth(t *testing.T, base string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(base + "/health"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("server did not become healthy")
}
