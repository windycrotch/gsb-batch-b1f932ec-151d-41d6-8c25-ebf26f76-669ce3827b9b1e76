package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/torrin-app/torrin/api/internal/middleware"
	"github.com/torrin-app/torrin/shared/auth"
	"github.com/torrin-app/torrin/shared/jobs"
	"github.com/torrin-app/torrin/shared/plans"
	"github.com/torrin-app/torrin/shared/usenet/nzb"
	"github.com/torrin-app/torrin/shared/usenet/nzburl"
)

// TestConv80609_URLStableLinkConvergesPostgres exercises the real handler +
// PostgreSQL path for the H1 hazard: the same stable NZB link is fetched by a
// indexer that re-rolls message ids, so the two bodies hash to different
// content hashes. The atomic URL→content mapping must bind both requests to one
// canonical job. Skipped unless TEST_DATABASE_URL is set.
func TestConv80609_URLStableLinkConvergesPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pg, err := jobs.NewPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()

	uniq := fmt.Sprintf("%d", time.Now().UnixNano())
	userID := "conv80609-url-user-" + uniq
	link := "https://indexer.example/api?t=get&id=conv80609-" + uniq + "&apikey=k"
	urlHash := nzburl.Hash(link)
	t.Cleanup(func() {
		pg.Pool().Exec(ctx, `DELETE FROM jobs WHERE user_id=$1`, userID)
		pg.Pool().Exec(ctx, `DELETE FROM nzb_url_hashes WHERE url_hash=$1`, urlHash)
	})

	slots := middleware.NewSlotTracker(pg)
	slots.Configure(1_000_000_000_000, 100)
	pub := &conv80609Pub{}
	srv := New(Deps{Jobs: pg, JobsPG: pg, Store: &fakeStore{}, Bus: pub, Slots: slots, Budget: 1_000_000_000_000})
	user := &auth.User{ID: userID, PlanID: "pro"}
	plan := plans.Pro

	bodyA := conv80609NZB("conv80609-url-a-" + uniq + "@x")
	bodyB := conv80609NZB("conv80609-url-b-" + uniq + "-rerolled@x")
	parsedA, _ := nzb.ParseBytes(bodyA)
	hashA := nzb.Hash(parsedA)
	parsedB, _ := nzb.ParseBytes(bodyB)
	hashB := nzb.Hash(parsedB)
	if hashA == hashB {
		t.Fatal("test bodies must produce distinct content hashes")
	}

	call := func(body []byte) (int, string, error) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/usenet/grab", nil)
		srv.ingestNZB(w, r, user, plan, body, "conv-url", "", true, link)
		var got jobs.Job
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			return w.Code, "", fmt.Errorf("decode: %w body=%s", err, w.Body.String())
		}
		return w.Code, got.ID, nil
	}

	code1, id1, err := call(bodyA)
	if err != nil {
		t.Fatal(err)
	}
	if code1 != http.StatusAccepted && code1 != http.StatusOK {
		t.Fatalf("first grab status=%d", code1)
	}
	// Concurrent re-fetches of the same link with the re-rolled body.
	const repeat = 8
	type callResult struct {
		code int
		id   string
		err  error
	}
	results := make([]callResult, repeat)
	var wg sync.WaitGroup
	for i := 0; i < repeat; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, id, err := call(bodyB)
			results[i] = callResult{code: code, id: id, err: err}
		}(i)
	}
	wg.Wait()
	for i, res := range results {
		if res.err != nil {
			t.Fatalf("repeat call %d: %v", i, res.err)
		}
		if res.id != id1 {
			t.Fatalf("repeat call %d returned id %q, want canonical %q (code=%d)", i, res.id, id1, res.code)
		}
	}

	rowsA, err := pg.ListByInfoHash(ctx, hashA)
	if err != nil {
		t.Fatal(err)
	}
	if len(rowsA) != 1 || rowsA[0].ID != id1 {
		t.Fatalf("canonical hash %s rows=%+v, want exactly %s", hashA, rowsA, id1)
	}
	rowsB, _ := pg.ListByInfoHash(ctx, hashB)
	if len(rowsB) != 0 {
		t.Fatalf("re-rolled hash %s must never create a job, got %d rows", hashB, len(rowsB))
	}
	mapped, err := pg.ContentHashByURL(ctx, urlHash)
	if err != nil || mapped != hashA {
		t.Fatalf("url mapping = %q err=%v, want %s", mapped, err, hashA)
	}
}
