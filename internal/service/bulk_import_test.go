package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"Post_Analyzer_Webserver/internal/importstore"
	"Post_Analyzer_Webserver/internal/models"
)

// newIdempotentTestService builds a PostService wired to a real
// file-backed import store in a temp directory, exercising the full
// service -> importstore -> posts-file path.
func newIdempotentTestService(t *testing.T) (*PostService, string) {
	t.Helper()
	dir := t.TempDir()
	postsPath := filepath.Join(dir, "posts.json")
	if err := os.WriteFile(postsPath, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}
	store := newFakeStorage()
	svc := NewPostService(store, nil)
	imp, err := importstore.NewFileStore(postsPath)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	svc.WithImportStore(imp)
	return svc, postsPath
}

func TestBulkCreate_AccountingInvariant(t *testing.T) {
	svc, _ := newIdempotentTestService(t)
	ctx := context.Background()

	req := &models.BulkCreateRequest{
		RequestID: "batch-1",
		Posts: []models.CreatePostRequest{
			{UserID: 1, Title: "ok one", Body: "body one"},
			{UserID: 1, Title: "", Body: "missing title"},      // invalid
			{UserID: 1, Title: "ok two", Body: ""},             // invalid
			{UserID: 1, Title: "ok three", Body: "body three"}, // valid
		},
	}
	resp, err := svc.BulkCreate(ctx, req)
	if err != nil {
		t.Fatalf("BulkCreate: %v", err)
	}
	if resp.Submitted != 4 {
		t.Errorf("Submitted = %d, want 4", resp.Submitted)
	}
	if resp.Created != 2 || resp.Failed != 2 {
		t.Errorf("Created/Failed = %d/%d, want 2/2", resp.Created, resp.Failed)
	}
	if resp.Created+resp.Failed != resp.Submitted {
		t.Fatalf("invariant violated: %d+%d != %d", resp.Created, resp.Failed, resp.Submitted)
	}
	if len(resp.Items) != 4 {
		t.Fatalf("Items len = %d, want one entry per submission", len(resp.Items))
	}
	// Every failure must carry a readable reason; none may be swallowed.
	for _, item := range resp.Items {
		if !item.Success && strings.TrimSpace(item.Reason) == "" {
			t.Errorf("failed item %d has no reason: %+v", item.Index, item)
		}
		if item.Success && item.PostID == 0 {
			t.Errorf("successful item %d has no post id", item.Index)
		}
	}
	// Legacy fields remain coherent for old clients.
	if len(resp.PostIDs) != 2 || len(resp.Errors) != 2 {
		t.Errorf("legacy PostIDs/Errors = %v/%v, want 2 each", resp.PostIDs, resp.Errors)
	}
}

func TestBulkCreate_IdempotentReplay(t *testing.T) {
	svc, _ := newIdempotentTestService(t)
	ctx := context.Background()

	req := &models.BulkCreateRequest{
		RequestID: "batch-idem",
		Posts: []models.CreatePostRequest{
			{UserID: 1, Title: "a", Body: "x"},
			{UserID: 1, Title: "b", Body: "y"},
		},
	}
	first, err := svc.BulkCreate(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if first.Replayed {
		t.Fatal("first submission must not be a replay")
	}

	second, err := svc.BulkCreate(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Replayed {
		t.Error("second submission with same request id must be a replay")
	}
	if second.Created != first.Created || second.Failed != first.Failed {
		t.Errorf("replay counts differ: %+v vs %+v", first, second)
	}
	// Post ids must be identical on replay — no duplicate rows created.
	for i := range first.Items {
		if first.Items[i] != second.Items[i] {
			t.Errorf("item %d differs on replay:\nfirst=%+v\nsecond=%+v",
				i, first.Items[i], second.Items[i])
		}
	}
}

func TestBulkCreate_PerItemValidationKeepsGoodEntries(t *testing.T) {
	svc, _ := newIdempotentTestService(t)
	ctx := context.Background()

	longBody := strings.Repeat("x", 10001)
	req := &models.BulkCreateRequest{
		RequestID: "batch-validate",
		Posts: []models.CreatePostRequest{
			{UserID: 1, Title: "good", Body: "fine"},
			{UserID: 1, Title: "too long body", Body: longBody},
			{UserID: 1, Title: "also good", Body: "also fine"},
		},
	}
	resp, err := svc.BulkCreate(ctx, req)
	if err != nil {
		t.Fatalf("a bad entry must not fail the whole request: %v", err)
	}
	if resp.Created != 2 || resp.Failed != 1 {
		t.Fatalf("Created/Failed = %d/%d, want 2/1", resp.Created, resp.Failed)
	}
	if !strings.Contains(resp.Items[1].Reason, "body too long") {
		t.Errorf("expected a readable length reason, got %q", resp.Items[1].Reason)
	}
}

func TestBulkCreate_FallbackStillAccountsPerItem(t *testing.T) {
	// No import store attached: the legacy path must still satisfy the
	// created+failed==submitted accounting contract.
	svc, _ := newTestService()
	ctx := context.Background()

	resp, err := svc.BulkCreate(ctx, &models.BulkCreateRequest{
		RequestID: "fallback",
		Posts: []models.CreatePostRequest{
			{UserID: 1, Title: "good", Body: "fine"},
			{UserID: 1, Title: "", Body: "bad"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Submitted != 2 || resp.Created != 1 || resp.Failed != 1 {
		t.Fatalf("fallback accounting wrong: %+v", resp)
	}
	if resp.Created+resp.Failed != resp.Submitted {
		t.Fatalf("fallback invariant violated: %+v", resp)
	}
}

func TestBulkCreate_RejectsOversizedBatch(t *testing.T) {
	svc, _ := newIdempotentTestService(t)
	posts := make([]models.CreatePostRequest, 1001)
	for i := range posts {
		posts[i] = models.CreatePostRequest{UserID: 1, Title: "t", Body: "b"}
	}
	if _, err := svc.BulkCreate(context.Background(),
		&models.BulkCreateRequest{RequestID: "big", Posts: posts}); err == nil {
		t.Fatal("expected an error for a >1000 batch")
	}
}
