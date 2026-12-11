package jobs

import (
	"context"
	"testing"
)

// TestConv80609_URLResolverFirstWins pins the stable-link → canonical-content
// mapping used by the grab entry: an obfuscated indexer that returns a fresh
// content hash on a later fetch must not move the mapping off the first job.
func TestConv80609_URLResolverFirstWins(t *testing.T) {
	repo, _ := queueTestPostgres(t)
	ctx := context.Background()
	urlHash := "conv80609-url-" + t.Name()
	t.Cleanup(func() {
		repo.Pool().Exec(ctx, `DELETE FROM nzb_url_hashes WHERE url_hash=$1`, urlHash)
	})

	got, err := repo.ResolveNzbURL(ctx, urlHash, "content-aaaa")
	if err != nil || got != "content-aaaa" {
		t.Fatalf("first resolve = %q, %v", got, err)
	}
	got, err = repo.ResolveNzbURL(ctx, urlHash, "content-bbbb-rerolled")
	if err != nil || got != "content-aaaa" {
		t.Fatalf("second resolve must keep first canonical hash, got %q, %v", got, err)
	}
	stored, err := repo.ContentHashByURL(ctx, urlHash)
	if err != nil || stored != "content-aaaa" {
		t.Fatalf("stored mapping = %q, %v", stored, err)
	}
}
