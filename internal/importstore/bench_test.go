package importstore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"Post_Analyzer_Webserver/internal/models"
)

// BenchmarkSingleThousandImport measures one 1000-post import (each body
// ~10KB) against a fresh file store — the exact SLO workload in
// isolation, uncontaminated by a store that has grown across batches.
func BenchmarkSingleThousandImport(b *testing.B) {
	body := strings.Repeat("a", 10000)
	dir := b.TempDir()
	postsPath := filepath.Join(dir, "posts.json")
	if err := os.WriteFile(postsPath, []byte("[]"), 0644); err != nil {
		b.Fatal(err)
	}
	store, err := NewFileStore(postsPath)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()

	valid := make([]ValidatedPost, 1000)
	for i := range valid {
		valid[i] = ValidatedPost{ItemIndex: i, UserID: 1, Title: fmt.Sprintf("t%04d", i), Body: body}
	}
	b.ResetTimer()
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		// Unique key per iteration so each runs a real first execution.
		key := fmt.Sprintf("bench-%d", n)
		res, err := store.IdempotentBatchCreate(ctx, key, valid, nil)
		if err != nil {
			b.Fatal(err)
		}
		if res.Replayed || res.Snapshot.Created != 1000 {
			b.Fatalf("unexpected result: %+v", res.Snapshot)
		}
	}
}

// TestProbeThousandImportLatency prints wall-clock latency for a single
// SLO-sized import so the number is visible without bench tooling.
func TestProbeThousandImportLatency(t *testing.T) {
	body := strings.Repeat("a", 10000)
	dir := t.TempDir()
	postsPath := filepath.Join(dir, "posts.json")
	if err := os.WriteFile(postsPath, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}
	store, err := NewFileStore(postsPath)
	if err != nil {
		t.Fatal(err)
	}
	valid := make([]ValidatedPost, 1000)
	for i := range valid {
		valid[i] = ValidatedPost{ItemIndex: i, UserID: 1, Title: fmt.Sprintf("t%04d", i), Body: body}
	}
	for run := 0; run < 5; run++ {
		start := time.Now()
		res, err := store.IdempotentBatchCreate(context.Background(),
			fmt.Sprintf("probe-%d", run), valid, nil)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("run %d: %s (created=%d replayed=%v) items=%d",
			run, elapsed.Round(time.Millisecond), res.Snapshot.Created, res.Replayed, len(res.Snapshot.Items))
	}
	_ = models.JobStatusQueued // keep models import if benchmark set changes
}
