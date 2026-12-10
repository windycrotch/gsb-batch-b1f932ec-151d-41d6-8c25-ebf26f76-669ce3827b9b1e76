package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rizzbase/engine/storage"
)

// abtxErrIndexFault is injected through the abtxIndexCommit seam to simulate
// an index rebuild/publish failure after the project snapshot is published.
var abtxErrIndexFault = errors.New("injected index commit failure")

func abtxTestProject(t *testing.T, name string) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".rizz")
	passphrase := "batch-transaction-passphrase"
	if _, err := CreateProject(path, name, passphrase); err != nil {
		t.Fatal(err)
	}
	return path, passphrase
}

func abtxAssertNoResidue(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("project lock directory remained: stat error=%v", err)
	}
	checkDir := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return
			}
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".rizzbase-") {
				t.Fatalf("temporary file remained after batch: %s", filepath.Join(dir, entry.Name()))
			}
		}
	}
	checkDir(filepath.Dir(path))
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		checkDir(path)
		checkDir(filepath.Join(path, "pages"))
	}
	report := storage.Diagnose(path)
	if report.Lock.Present {
		t.Fatalf("diagnose reports a present lock: %#v", report.Lock)
	}
	if len(report.TempFiles) != 0 {
		t.Fatalf("diagnose reports temporary files: %v", report.TempFiles)
	}
}

func abtxCount(t *testing.T, path, passphrase string) (lobbies, yaps, receipts, events, ops int) {
	t.Helper()
	project, err := OpenProject(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	lobbies = len(project.Lobbies)
	for _, lobby := range project.Lobbies {
		yaps += len(lobby.Yaps)
	}
	receipts = len(project.BatchCommits)
	events = len(project.Events)
	if project.Sync != nil {
		ops = len(project.Sync.Operations)
	}
	return
}

func abtxSampleMutations(prefix string, lobbies, yapsPerLobby int) []BatchMutation {
	mutations := make([]BatchMutation, 0, lobbies*(1+yapsPerLobby))
	for l := 0; l < lobbies; l++ {
		lobbyID := fmt.Sprintf("%s-lobby-%02d", prefix, l)
		mutations = append(mutations, BatchMutation{
			Operation: "lobby.create", LobbyID: lobbyID, Name: fmt.Sprintf("Lobby %d", l),
		})
		for y := 0; y < yapsPerLobby; y++ {
			mutations = append(mutations, BatchMutation{
				Operation: "yap.create", LobbyID: lobbyID, YapID: fmt.Sprintf("yap-%02d", y),
				Data: json.RawMessage(fmt.Sprintf(`{"l":%d,"y":%d,"v":"%s"}`, l, y, prefix)),
			})
		}
	}
	return mutations
}

func abtxBytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestApplyProjectBatchIndexFailureRollsBackDataAndIndex proves the H3 path:
// an index commit failure after the project snapshot is published rolls both
// the project state and the index sidecar back to the pre-batch state, and a
// retry of the identical batch then applies exactly once.
func TestApplyProjectBatchIndexFailureRollsBackDataAndIndex(t *testing.T) {
	for _, paged := range []bool{false, true} {
		t.Run(map[bool]string{false: "v1", true: "v2"}[paged], func(t *testing.T) {
			path, passphrase := abtxTestProject(t, "rollback")
			if paged {
				path = filepath.Join(t.TempDir(), "rollback-paged.rizz")
				if _, err := CreateProjectPaged(path, "rollback paged", passphrase); err != nil {
					t.Fatal(err)
				}
			}
			lobby, err := CreateLobby(path, passphrase, "indexed lobby")
			if err != nil {
				t.Fatal(err)
			}
			if err := CreateYap(path, passphrase, lobby.ID, "seed", json.RawMessage(`{"meta":{"status":"seed"}}`)); err != nil {
				t.Fatal(err)
			}
			if err := CreateProjectIndex(path, passphrase, "status", "meta.status"); err != nil {
				t.Fatal(err)
			}

			sidecar := indexSidecarPath(path)
			beforePlain, err := storage.Read(path, passphrase)
			if err != nil {
				t.Fatal(err)
			}
			beforeIndex, err := os.ReadFile(sidecar)
			if err != nil {
				t.Fatal(err)
			}
			beforeFingerprint, err := storage.SnapshotFingerprint(path)
			if err != nil {
				t.Fatal(err)
			}

			batch := []BatchMutation{
				{Operation: "lobby.create", LobbyID: "rollback-target", Name: "must vanish"},
				{Operation: "yap.create", LobbyID: "rollback-target", YapID: "doc-1", Data: json.RawMessage(`{"meta":{"status":"new"}}`)},
				{Operation: "yap.update", LobbyID: lobby.ID, YapID: "seed", Data: json.RawMessage(`{"meta":{"status":"changed"}}`)},
			}

			originalCommit := indexCatalogCommit
			indexCatalogCommit = func(string, string, *indexCatalog) error {
				return abtxErrIndexFault
			}
			t.Cleanup(func() { indexCatalogCommit = originalCommit })

			err = ApplyProjectBatch(path, passphrase, batch)
			if !errors.Is(err, abtxErrIndexFault) {
				t.Fatalf("index-fault batch error = %v, want injected fault", err)
			}
			indexCatalogCommit = originalCommit

			afterPlain, err := storage.Read(path, passphrase)
			if err != nil {
				t.Fatal(err)
			}
			if !abtxBytesEqual(afterPlain, beforePlain) {
				t.Fatal("project plaintext was not restored to its pre-batch state after index failure")
			}
			afterIndex, err := os.ReadFile(sidecar)
			if err != nil {
				t.Fatal(err)
			}
			if !abtxBytesEqual(afterIndex, beforeIndex) {
				t.Fatal("index sidecar was not restored to its pre-batch bytes after index failure")
			}
			if !paged {
				currentFingerprint, err := storage.SnapshotFingerprint(path)
				if err != nil {
					t.Fatal(err)
				}
				if currentFingerprint != beforeFingerprint {
					t.Fatal("project fingerprint changed after rolled-back index failure")
				}
				catalog, found, err := readIndexCatalog(path, passphrase)
				if err != nil || !found || catalog.Snapshot != beforeFingerprint {
					t.Fatalf("restored index catalog inconsistent: found=%v err=%v catalog=%+v", found, err, catalog)
				}
			}
			project, err := OpenProject(path, passphrase)
			if err != nil {
				t.Fatal(err)
			}
			if _, exists := project.Lobbies["rollback-target"]; exists {
				t.Fatal("rolled-back batch left the new lobby in the project")
			}
			if got := project.Lobbies[lobby.ID].Yaps["seed"]; string(got) != `{"meta":{"status":"seed"}}` {
				t.Fatalf("rolled-back update persisted: %s", got)
			}
			abtxAssertNoResidue(t, path)

			// Retry the exact same batch with the fault removed: it must
			// succeed and apply exactly once.
			if err := ApplyProjectBatch(path, passphrase, batch, 3*time.Second); err != nil {
				t.Fatalf("retry after rolled-back index failure: %v", err)
			}
			lobbies, yaps, receipts, _, _ := abtxCount(t, path, passphrase)
			if lobbies != 2 || yaps != 2 || receipts != 1 {
				t.Fatalf("after retry counts lobbies=%d yaps=%d receipts=%d, want 2/2/1", lobbies, yaps, receipts)
			}
			catalog, found, err := readIndexCatalog(path, passphrase)
			if err != nil || !found {
				t.Fatal(err)
			}
			fingerprint, err := storage.SnapshotFingerprint(path)
			if err != nil {
				t.Fatal(err)
			}
			if catalog.Snapshot != fingerprint || !catalog.Ready {
				t.Fatalf("index not consistent after retry: snapshot match=%v ready=%v", catalog.Snapshot == fingerprint, catalog.Ready)
			}
			// A third identical replay is the idempotent retry path.
			if err := ApplyProjectBatch(path, passphrase, batch, 3*time.Second); err != nil {
				t.Fatalf("idempotent replay failed: %v", err)
			}
			lobbies, yaps, receipts, _, _ = abtxCount(t, path, passphrase)
			if lobbies != 2 || yaps != 2 || receipts != 1 {
				t.Fatalf("idempotent replay changed counts: lobbies=%d yaps=%d receipts=%d", lobbies, yaps, receipts)
			}
			abtxAssertNoResidue(t, path)
		})
	}
}

// TestApplyProjectBatchMidConflictLeavesNoTrace exercises H1: a conflict at
// any position rolls the whole batch back; retrying the identical failing
// batch keeps failing deterministically without accumulating partial state.
func TestApplyProjectBatchMidConflictLeavesNoTrace(t *testing.T) {
	path, passphrase := abtxTestProject(t, "mid-conflict")
	seedLobby, err := CreateLobby(path, passphrase, "existing")
	if err != nil {
		t.Fatal(err)
	}
	before, err := storage.Read(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	batch := make([]BatchMutation, 0, 52)
	for i := 0; i < 50; i++ {
		batch = append(batch, BatchMutation{
			Operation: "yap.create", LobbyID: seedLobby.ID, YapID: fmt.Sprintf("doc-%03d", i),
			Data: json.RawMessage(fmt.Sprintf(`{"i":%d}`, i)),
		})
	}
	// Conflicts with a Yap created earlier in this same batch.
	batch = append(batch, BatchMutation{
		Operation: "yap.create", LobbyID: seedLobby.ID, YapID: "doc-000", Data: json.RawMessage(`{"dup":true}`),
	})
	batch = append(batch, BatchMutation{
		Operation: "lobby.create", LobbyID: "doomed", Name: "never",
	})
	if err := ApplyProjectBatch(path, passphrase, batch); !errors.Is(err, ErrYapExists) {
		t.Fatalf("mid-batch conflict error = %v, want ErrYapExists", err)
	}
	after, err := storage.Read(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	if !abtxBytesEqual(after, before) {
		t.Fatal("failed batch changed the project plaintext")
	}
	lobbies, yaps, receipts, _, _ := abtxCount(t, path, passphrase)
	if lobbies != 1 || yaps != 0 || receipts != 0 {
		t.Fatalf("partial state after conflict: lobbies=%d yaps=%d receipts=%d", lobbies, yaps, receipts)
	}
	abtxAssertNoResidue(t, path)

	if err := ApplyProjectBatch(path, passphrase, batch); !errors.Is(err, ErrYapExists) {
		t.Fatalf("retry of failing batch error = %v, want ErrYapExists", err)
	}
	lobbies, yaps, receipts, _, _ = abtxCount(t, path, passphrase)
	if lobbies != 1 || yaps != 0 || receipts != 0 {
		t.Fatalf("retry accumulated state: lobbies=%d yaps=%d receipts=%d", lobbies, yaps, receipts)
	}
	abtxAssertNoResidue(t, path)
}

// TestApplyProjectBatchAcceptsMaxMutations verifies the 100-mutation cap is
// accepted as one commit and all documents land together.
func TestApplyProjectBatchAcceptsMaxMutations(t *testing.T) {
	path, passphrase := abtxTestProject(t, "max-batch")
	batch := abtxSampleMutations("max", 1, MaxProjectBatchMutations-1)
	if len(batch) != MaxProjectBatchMutations {
		t.Fatalf("batch length = %d", len(batch))
	}
	if err := ApplyProjectBatch(path, passphrase, batch); err != nil {
		t.Fatalf("100-mutation batch: %v", err)
	}
	lobbies, yaps, receipts, _, _ := abtxCount(t, path, passphrase)
	if lobbies != 1 || yaps != MaxProjectBatchMutations-1 || receipts != 1 {
		t.Fatalf("max batch counts lobbies=%d yaps=%d receipts=%d", lobbies, yaps, receipts)
	}
	abtxAssertNoResidue(t, path)
}

// TestApplyProjectBatchConcurrentDistinctBatches runs independent batches
// against one project; the lock serializes them and every batch commits exactly
// its own data.
func TestApplyProjectBatchConcurrentDistinctBatches(t *testing.T) {
	path, passphrase := abtxTestProject(t, "concurrent-distinct")
	const workers = 6
	const yapsPerLobby = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			batch := abtxSampleMutations(fmt.Sprintf("w%02d", w), 1, yapsPerLobby)
			if err := ApplyProjectBatch(path, passphrase, batch, 5*time.Second); err != nil {
				errs <- fmt.Errorf("worker %d: %w", w, err)
			}
		}(w)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	lobbies, yaps, receipts, _, _ := abtxCount(t, path, passphrase)
	if lobbies != workers || yaps != workers*yapsPerLobby || receipts != workers {
		t.Fatalf("concurrent counts lobbies=%d yaps=%d receipts=%d, want %d/%d/%d",
			lobbies, yaps, receipts, workers, workers*yapsPerLobby, workers)
	}
	abtxAssertNoResidue(t, path)
}

// TestApplyProjectBatchConcurrentZeroWaitExplicitBusyOrSuccess verifies the
// no-wait contention contract: a late comer either commits or receives the
// typed busy error with no half products.
func TestApplyProjectBatchConcurrentZeroWaitExplicitBusyOrSuccess(t *testing.T) {
	path, passphrase := abtxTestProject(t, "concurrent-zero-wait")
	const workers = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	var success, busy, otherErr int
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			batch := abtxSampleMutations(fmt.Sprintf("z%02d", w), 1, 4)
			err := ApplyProjectBatch(path, passphrase, batch)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				success++
			case errors.Is(err, storage.ErrBusy):
				busy++
			default:
				otherErr++
				t.Errorf("worker %d unexpected error: %v", w, err)
			}
		}(w)
	}
	close(start)
	wg.Wait()
	t.Logf("zero-wait contention: success=%d busy=%d other=%d", success, busy, otherErr)
	if success == 0 {
		t.Fatal("no batch succeeded under concurrent zero-wait contention")
	}
	lobbies, yaps, receipts, _, _ := abtxCount(t, path, passphrase)
	if lobbies != success || receipts != success {
		t.Fatalf("counts lobbies=%d receipts=%d do not match successes=%d", lobbies, receipts, success)
	}
	if yaps != success*4 {
		t.Fatalf("yaps=%d, want %d (one lobby with 4 yaps per successful batch)", yaps, success*4)
	}
	abtxAssertNoResidue(t, path)
}

// TestApplyProjectBatchSameBatchConcurrentIsIdempotent is the H2/I1 duplicate
// guard: several callers retry the exact same batch concurrently. Exactly one
// application may land; the rest observe the receipt and succeed. With sync
// enabled the signed journal contains exactly one operation per mutation with
// contiguous sequences.
func TestApplyProjectBatchSameBatchConcurrentIsIdempotent(t *testing.T) {
	path, passphrase := abtxTestProject(t, "same-batch-concurrent")
	if _, err := InitializeProjectSync(path, passphrase); err != nil {
		t.Fatal(err)
	}
	batch := []BatchMutation{
		{Operation: "lobby.create", LobbyID: "shared", Name: "shared"},
		{Operation: "yap.create", LobbyID: "shared", YapID: "a", Data: json.RawMessage(`{"n":1}`)},
		{Operation: "yap.create", LobbyID: "shared", YapID: "b", Data: json.RawMessage(`{"n":2}`)},
		{Operation: "yap.update", LobbyID: "shared", YapID: "a", Data: json.RawMessage(`{"n":3}`)},
	}
	const callers = 4
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- ApplyProjectBatch(path, passphrase, batch, 5*time.Second)
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent identical batch failed: %v", err)
		}
	}
	lobbies, yaps, receipts, _, ops := abtxCount(t, path, passphrase)
	if lobbies != 1 || yaps != 2 || receipts != 1 {
		t.Fatalf("idempotent concurrent batch counts lobbies=%d yaps=%d receipts=%d", lobbies, yaps, receipts)
	}
	if ops != len(batch) {
		t.Fatalf("sync journal operations=%d, want %d (no duplicate events)", ops, len(batch))
	}
	project, err := OpenProject(path, passphrase)
	if err != nil {
		t.Fatal(err)
	}
	for i, operation := range project.Sync.Operations {
		if operation.ID.Sequence != uint64(i+1) {
			t.Fatalf("journal sequence at %d = %d, want %d", i, operation.ID.Sequence, i+1)
		}
	}
	abtxAssertNoResidue(t, path)

	if err := ApplyProjectBatch(path, passphrase, batch, 5*time.Second); err != nil {
		t.Fatalf("sequential retry of committed batch: %v", err)
	}
	_, _, receipts, _, ops = abtxCount(t, path, passphrase)
	if receipts != 1 || ops != len(batch) {
		t.Fatalf("sequential retry duplicated state: receipts=%d ops=%d", receipts, ops)
	}
}

// TestProjectTwoHundredSequentialCommitsAndReopen is the A6 stability
// acceptance: 200 consecutive batches on one project, then reopen and verify
// every successful batch's data is present exactly once. This test name does
// not match the short Batch/Concurrent probe selectors because it is long;
// run it explicitly or via the full package suite.
func TestProjectTwoHundredSequentialCommitsAndReopen(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		name := "two-hundred-plain"
		if indexed {
			name = "two-hundred-indexed"
		}
		t.Run(name, func(t *testing.T) {
			path, passphrase := abtxTestProject(t, name)
			if indexed {
				if err := CreateProjectIndex(path, passphrase, "item", "i"); err != nil {
					t.Fatal(err)
				}
			}
			const batches = 200
			const yapsPerBatch = 2
			for b := 0; b < batches; b++ {
				lobbyID := fmt.Sprintf("batch-%03d", b)
				mutations := make([]BatchMutation, 0, 1+yapsPerBatch)
				mutations = append(mutations, BatchMutation{
					Operation: "lobby.create", LobbyID: lobbyID, Name: fmt.Sprintf("Batch %d", b),
				})
				for y := 0; y < yapsPerBatch; y++ {
					mutations = append(mutations, BatchMutation{
						Operation: "yap.create", LobbyID: lobbyID, YapID: fmt.Sprintf("doc-%02d", y),
						Data: json.RawMessage(fmt.Sprintf(`{"i":%d,"b":%d}`, b*yapsPerBatch+y, b)),
					})
				}
				if err := ApplyProjectBatch(path, passphrase, mutations, 5*time.Second); err != nil {
					t.Fatalf("batch %d failed: %v", b, err)
				}
			}
			project, err := OpenProject(path, passphrase)
			if err != nil {
				t.Fatalf("reopen after 200 batches: %v", err)
			}
			if len(project.Lobbies) != batches {
				t.Fatalf("lobbies=%d, want %d", len(project.Lobbies), batches)
			}
			totalYaps := 0
			for b := 0; b < batches; b++ {
				lobby, ok := project.Lobbies[fmt.Sprintf("batch-%03d", b)]
				if !ok {
					t.Fatalf("missing lobby batch-%03d", b)
				}
				if len(lobby.Yaps) != yapsPerBatch {
					t.Fatalf("batch %d yaps=%d, want %d", b, len(lobby.Yaps), yapsPerBatch)
				}
				totalYaps += len(lobby.Yaps)
			}
			if totalYaps != batches*yapsPerBatch {
				t.Fatalf("total yaps=%d, want %d", totalYaps, batches*yapsPerBatch)
			}
			if len(project.BatchCommits) != batches {
				t.Fatalf("receipts=%d, want %d", len(project.BatchCommits), batches)
			}
			abtxAssertNoResidue(t, path)

			if indexed {
				fingerprint, err := storage.SnapshotFingerprint(path)
				if err != nil {
					t.Fatal(err)
				}
				catalog, found, err := readIndexCatalog(path, passphrase)
				if err != nil || !found {
					t.Fatalf("index catalog missing after stress: %v", err)
				}
				if catalog.Snapshot != fingerprint || !catalog.Ready {
					t.Fatalf("index stale or disabled after stress: snapshotMatch=%v ready=%v",
						catalog.Snapshot == fingerprint, catalog.Ready)
				}
				pageLimit := 5
				page, err := QueryYapPage(path, passphrase, "batch-000", QueryOptions{
					Where: []Filter{{Field: "i", Operator: ">=", Value: json.RawMessage("0")}},
					Limit: &pageLimit,
				})
				if err != nil {
					t.Fatalf("indexed query after stress: %v", err)
				}
				if len(page.Yaps) != 2 {
					t.Fatalf("indexed page returned %d yaps, want 2 (only batch-000 has 2 yaps)", len(page.Yaps))
				}
			}
		})
	}
}
