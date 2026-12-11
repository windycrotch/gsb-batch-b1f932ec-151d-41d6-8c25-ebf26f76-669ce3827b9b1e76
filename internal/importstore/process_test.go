package importstore

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"Post_Analyzer_Webserver/internal/storage"
)

// TestFileImport_CrossProcessSameKey proves the idempotency guarantee
// holds across separate OS processes, not just goroutines: two worker
// processes launched simultaneously with the same request id must
// produce one execution, one replay, and exactly one set of posts.
//
// The child mode is entered when IMPORT_TEST_CHILD is set; it performs a
// single IdempotentBatchCreate and prints "EXECUTED" or "REPLAYED".
func TestFileImport_CrossProcessSameKey(t *testing.T) {
	if os.Getenv("IMPORT_TEST_CHILD") == "1" {
		runImportChild()
		return
	}

	dir := t.TempDir()
	postsPath := filepath.Join(dir, "posts.json")
	if err := os.WriteFile(postsPath, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}
	// Barrier directory: each child drops one marker, then waits until
	// markers exist for all children so the races overlap.
	barrier := filepath.Join(dir, "barrier")
	if err := os.MkdirAll(barrier, 0755); err != nil {
		t.Fatal(err)
	}

	const n = 4
	var wg sync.WaitGroup
	outputs := make([]string, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run", "TestFileImport_CrossProcessSameKey")
			cmd.Env = append(os.Environ(),
				"IMPORT_TEST_CHILD=1",
				"IMPORT_TEST_POSTS="+postsPath,
				"IMPORT_TEST_KEY=cross-key",
				"IMPORT_TEST_BARRIER="+barrier,
				"IMPORT_TEST_PEERS="+fmt.Sprint(n),
				"IMPORT_TEST_SELF="+fmt.Sprint(i),
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				outputs[i] = "ERROR: " + err.Error() + " " + string(out)
				return
			}
			outputs[i] = strings.TrimSpace(string(out))
		}(i)
	}
	wg.Wait()

	executed, replayed := 0, 0
	for _, out := range outputs {
		switch {
		case strings.Contains(out, "EXECUTED"):
			executed++
		case strings.Contains(out, "REPLAYED"):
			replayed++
		default:
			t.Fatalf("unexpected child output: %q", out)
		}
	}
	if executed != 1 || replayed != n-1 {
		t.Fatalf("cross-process: executed=%d replayed=%d, want 1 and %d", executed, replayed, n-1)
	}

	raw, err := os.ReadFile(postsPath)
	if err != nil {
		t.Fatal(err)
	}
	var posts []storage.Post
	if err := json.Unmarshal(raw, &posts); err != nil {
		t.Fatal(err)
	}
	// The child batch contains two valid posts; four processes must still
	// leave exactly two behind.
	if len(posts) != 2 {
		t.Fatalf("cross-process duplicates created %d posts, want 2", len(posts))
	}
}

// runImportChild is the child-process body: wait on a barrier so all
// children race as tightly as possible, then run one batch.
func runImportChild() {
	postsPath := os.Getenv("IMPORT_TEST_POSTS")
	key := os.Getenv("IMPORT_TEST_KEY")
	barrier := os.Getenv("IMPORT_TEST_BARRIER")
	peers := os.Getenv("IMPORT_TEST_PEERS")
	self := os.Getenv("IMPORT_TEST_SELF")

	// Announce arrival, then wait for all peers before racing the lock.
	_ = os.WriteFile(filepath.Join(barrier, "child-"+self), []byte("ready"), 0644)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		matches, _ := filepath.Glob(filepath.Join(barrier, "child-*"))
		if fmt.Sprint(len(matches)) == peers {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	store, err := NewFileStore(postsPath)
	if err != nil {
		fmt.Println("ERROR:", err.Error())
		os.Exit(1)
	}
	valid := []ValidatedPost{
		{ItemIndex: 0, UserID: 1, Title: "cross one", Body: "body one"},
		{ItemIndex: 1, UserID: 1, Title: "cross two", Body: "body two"},
	}
	res, err := store.IdempotentBatchCreate(context.Background(), key, valid, nil)
	if err != nil {
		fmt.Println("ERROR:", err.Error())
		os.Exit(1)
	}
	if res.Replayed {
		fmt.Println("REPLAYED")
	} else {
		fmt.Println("EXECUTED")
	}
}
