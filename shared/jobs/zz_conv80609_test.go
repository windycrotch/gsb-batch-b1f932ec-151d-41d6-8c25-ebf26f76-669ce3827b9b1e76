package jobs

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// TestConv80609_FiftyRequestsTwentySameHash is the repository-level A7/A4
// scenario against real PostgreSQL with advisory locks and the unique
// user/hash index: 50 concurrent admits, 20 for one content hash (mixed
// case), 30 distinct contents, plan concurrency 4.
func TestConv80609_FiftyRequestsTwentySameHash(t *testing.T) {
	repo, userID := queueTestPostgres(t)
	ctx := context.Background()
	const total, sameCount, maxConcurrent = 50, 20, 4

	sameHash := "conv80609samehash000000000000000000000001"
	type outcome struct {
		d   Admission
		id  string
		err error
	}
	outcomes := make([]outcome, total)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			hash := sameHash
			if i >= sameCount {
				hash = fmt.Sprintf("conv80609distinct%03d0000000000000000000000", i-sameCount)
			}
			if i%2 == 0 && i < sameCount {
				hash = conv80609UpperHash(hash)
			}
			j := &Job{UserID: userID, InfoHash: hash, Source: SourceUsenet, BudgetGated: true, FileSize: 1000}
			d, err := repo.Admit(ctx, j, maxConcurrent, 100, 1_000_000_000_000)
			outcomes[i] = outcome{d: d, id: j.ID, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	canonical := ""
	sameResults := map[string]int{}
	admitted := 0
	queued := 0
	for i, o := range outcomes {
		if o.err != nil {
			t.Fatalf("attempt %d: %v", i, o.err)
		}
		switch o.d {
		case AdmissionAdmitted:
			admitted++
		case AdmissionQueued:
			queued++
		case AdmissionExisting:
		default:
			t.Fatalf("attempt %d unexpected disposition %q", i, o.d)
		}
		if i < sameCount {
			sameResults[o.id]++
			if canonical == "" {
				canonical = o.id
			}
		}
	}
	if len(sameResults) != 1 {
		t.Fatalf("20 same-hash admits produced %d ids: %v", len(sameResults), sameResults)
	}
	if sameResults[canonical] != sameCount {
		t.Fatalf("canonical %s reused %d times, want %d", canonical, sameResults[canonical], sameCount)
	}

	rows, err := repo.ListByUser(ctx, userID, 200)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 31 {
		t.Fatalf("account rows=%d, want 31", len(rows))
	}
	active, waiting := 0, 0
	activeHashes := map[string]int{}
	for _, j := range rows {
		switch j.Status {
		case StatusPending, StatusDownloading, StatusProcessing, StatusPublishing:
			active++
			activeHashes[j.InfoHash]++
		case StatusQueued:
			waiting++
		}
	}
	if active > maxConcurrent {
		t.Fatalf("active=%d exceeds cap %d", active, maxConcurrent)
	}
	if active != maxConcurrent {
		t.Fatalf("active=%d, want cap %d", active, maxConcurrent)
	}
	if waiting != len(rows)-active {
		t.Fatalf("queued=%d inconsistent with rows", waiting)
	}
	for h, n := range activeHashes {
		if n > 1 {
			t.Fatalf("hash %s has %d active rows", h, n)
		}
	}
	if admitted != maxConcurrent {
		t.Fatalf("AdmissionAdmitted count=%d, want %d", admitted, maxConcurrent)
	}
	if admitted+queued+sameCount-1 != total {
		t.Fatalf("disposition totals admitted=%d queued=%d existing=%d", admitted, queued, sameCount-1)
	}
}

func conv80609UpperHash(h string) string {
	b := []byte(h)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 32
		}
	}
	return string(b)
}

// TestConv80609_PromotionOrderAndNoDoubleActive drains a full queue through
// PromoteQueued while slots free, verifying priority/FIFO ordering and the
// invariant that the per-user slot cap is never exceeded. Same-hash blocking
// across accounts is covered by TestSameHashClaimsAcrossAccountsAndStaleScheduler.
func TestConv80609_PromotionOrderAndNoDoubleActive(t *testing.T) {
	repo, userID := queueTestPostgres(t)
	ctx := context.Background()
	const cap = 2

	// Two running jobs occupy both slots.
	running := []*Job{
		{UserID: userID, InfoHash: "conv80609-run-a", Source: SourceUsenet, Status: StatusDownloading, Priority: 0, FileSize: 10},
		{UserID: userID, InfoHash: "conv80609-run-b", Source: SourceUsenet, Status: StatusDownloading, Priority: 0, FileSize: 10},
	}
	for _, j := range running {
		if err := repo.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	// Queued work with distinct hashes and priorities. Creation order is
	// low(0), high(9), mid(5); promotion must follow priority then submission.
	queued := []*Job{
		{UserID: userID, InfoHash: "conv80609-q-low", Source: SourceUsenet, Status: StatusQueued, Priority: 0, FileSize: 10},
		{UserID: userID, InfoHash: "conv80609-q-high", Source: SourceUsenet, Status: StatusQueued, Priority: 9, FileSize: 10},
		{UserID: userID, InfoHash: "conv80609-q-mid", Source: SourceUsenet, Status: StatusQueued, Priority: 5, FileSize: 10},
	}
	for _, j := range queued {
		if err := repo.Create(ctx, j); err != nil {
			t.Fatal(err)
		}
	}

	// Nothing promotes while slots are full.
	for _, q := range queued {
		if got, err := repo.PromoteQueued(ctx, q.ID, cap, 1_000_000_000_000); err != nil || got != nil {
			t.Fatalf("full slots: %s promoted=%v err=%v", q.InfoHash, got, err)
		}
	}

	// Free both slots (mark complete, leaving the history out of the
	// concurrency states).
	for _, j := range running {
		j.Status = StatusComplete
		if err := repo.Update(ctx, j); err != nil {
			t.Fatal(err)
		}
	}

	first, err := repo.PromoteQueued(ctx, queued[1].ID, cap, 1_000_000_000_000)
	if err != nil || first == nil || first.ID != queued[1].ID {
		t.Fatalf("highest priority should promote first: %+v err=%v", first, err)
	}
	second, err := repo.PromoteQueued(ctx, queued[2].ID, cap, 1_000_000_000_000)
	if err != nil || second == nil || second.ID != queued[2].ID {
		t.Fatalf("next priority should promote second: %+v err=%v", second, err)
	}
	// Both slots are now occupied; the low-priority job must wait.
	low, err := repo.PromoteQueued(ctx, queued[0].ID, cap, 1_000_000_000_000)
	if err != nil || low != nil {
		t.Fatalf("q-low must wait for a free slot: %+v err=%v", low, err)
	}
	active, _ := repo.DownloadingCount(ctx, userID)
	if active != cap {
		t.Fatalf("active=%d want cap %d", active, cap)
	}

	// Completing the two promoted jobs frees slots; the low job then advances.
	for _, id := range []string{queued[1].ID, queued[2].ID} {
		j, err := repo.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		j.Status = StatusComplete
		if err := repo.Update(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	third, err := repo.PromoteQueued(ctx, queued[0].ID, cap, 1_000_000_000_000)
	if err != nil || third == nil || third.ID != queued[0].ID || third.Status != StatusPending {
		t.Fatalf("q-low should promote after slots free: %+v err=%v", third, err)
	}
}

func conv80609ActiveState(s Status) bool {
	return s == StatusPending || s == StatusDownloading || s == StatusProcessing || s == StatusPublishing
}

// TestConv80609_BudgetGateQueuesAndRecovers verifies A6 at the admission and
// promotion primitives: insufficient budget parks a gated job; raising the
// available budget lets PromoteQueued advance it automatically.
func TestConv80609_BudgetGateQueuesAndRecovers(t *testing.T) {
	repo, userID := queueTestPostgres(t)
	ctx := context.Background()

	// Budget cap 0 with a 1GB admission headroom → the gated job queues.
	j := &Job{UserID: userID, InfoHash: "conv80609-budget-1", Source: SourceUsenet, BudgetGated: true, FileSize: 10_000_000_000}
	d, err := repo.Admit(ctx, j, 4, 100, 0)
	if err != nil || d != AdmissionQueued || j.Status != StatusQueued {
		t.Fatalf("zero budget should queue: d=%s status=%s err=%v", d, j.Status, err)
	}
	// Promotion with the same exhausted budget (5GB headroom) stays parked.
	if got, err := repo.PromoteQueued(ctx, j.ID, 4, 0); err != nil || got != nil {
		t.Fatalf("exhausted budget must not promote: got=%v err=%v", got, err)
	}
	// Budget recovers (e.g. completed jobs leave budgetStates); the wake/drain
	// path calls PromoteQueued with the configured cap and the job advances.
	got, err := repo.PromoteQueued(ctx, j.ID, 4, 1_000_000_000_000)
	if err != nil || got == nil || got.ID != j.ID || got.Status != StatusPending {
		t.Fatalf("recovered budget should promote: got=%+v err=%v", got, err)
	}
}

// TestConv80609_DeleteRetryReconcilesCounts verifies A8 on PostgreSQL: after
// deleting rows and retrying a failed one, queue and budget aggregates equal
// the remaining rows and no hash keeps two active claims.
func TestConv80609_DeleteRetryReconcilesCounts(t *testing.T) {
	repo, userID := queueTestPostgres(t)
	ctx := context.Background()

	var ids []string
	for i := 0; i < 6; i++ {
		j := &Job{UserID: userID, InfoHash: fmt.Sprintf("conv80609-recon-pg-%02d", i),
			Source: SourceUsenet, BudgetGated: true, FileSize: 1_000_000_000, Priority: 0}
		d, err := repo.Admit(ctx, j, 2, 100, 1_000_000_000_000)
		if err != nil {
			t.Fatal(err)
		}
		if d != AdmissionAdmitted && d != AdmissionQueued {
			t.Fatalf("setup %d disposition %s", i, d)
		}
		ids = append(ids, j.ID)
	}
	beforeActive, _ := repo.DownloadingCount(ctx, userID)
	beforeQueued, _ := repo.QueuedCount(ctx, userID)
	beforeBudget, _ := repo.BudgetUsed(ctx)

	// Delete one active (first two were admitted under cap 2) and one queued.
	if err := repo.Delete(ctx, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := repo.Delete(ctx, ids[2]); err != nil {
		t.Fatal(err)
	}
	// Fail then retry a remaining queued job through Readmit.
	failed, err := repo.Get(ctx, ids[3])
	if err != nil {
		t.Fatal(err)
	}
	failed.Status = StatusFailed
	if err := repo.Update(ctx, failed); err != nil {
		t.Fatal(err)
	}
	d, retried, err := repo.Readmit(ctx, ids[3], 2, 100, 1_000_000_000_000)
	if err != nil || retried == nil || retried.ID != ids[3] {
		t.Fatalf("readmit: d=%s retried=%+v err=%v", d, retried, err)
	}

	rows, err := repo.ListByUser(ctx, userID, 100)
	if err != nil {
		t.Fatal(err)
	}
	wantActive, wantQueued, wantBudget := 0, 0, int64(0)
	activeHashes := map[string]int{}
	for _, j := range rows {
		if conv80609ActiveState(j.Status) {
			wantActive++
			activeHashes[j.InfoHash]++
		}
		if j.Status == StatusQueued {
			wantQueued++
		}
		if j.Status == StatusPending || j.Status == StatusDownloading || j.Status == StatusProcessing ||
			j.Status == StatusPublishing || j.Status == StatusSeeding {
			if j.FileSize > 0 {
				wantBudget += j.FileSize
			} else {
				wantBudget += 5_000_000_000
			}
		}
	}
	gotActive, _ := repo.DownloadingCount(ctx, userID)
	gotQueued, _ := repo.QueuedCount(ctx, userID)
	gotBudget, _ := repo.BudgetUsed(ctx)
	if gotActive != wantActive || gotQueued != wantQueued || gotBudget != wantBudget {
		t.Fatalf("aggregate drift: active got=%d want=%d; queued got=%d want=%d; budget got=%d want=%d (before active=%d queued=%d budget=%d)",
			gotActive, wantActive, gotQueued, wantQueued, gotBudget, wantBudget, beforeActive, beforeQueued, beforeBudget)
	}
	for h, n := range activeHashes {
		if n > 1 {
			t.Fatalf("hash %s has %d active rows after delete/retry", h, n)
		}
	}
	if _, err := repo.Get(ctx, ids[0]); err == nil {
		t.Fatal("deleted active row still readable")
	}
	if _, err := repo.Get(ctx, ids[2]); err == nil {
		t.Fatal("deleted queued row still readable")
	}
}
