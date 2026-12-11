package domain

import (
	"context"
	"testing"
)

func TestSequentialIDGenerator_StableAndUnique(t *testing.T) {
	g := NewSequentialIDGenerator("grp-")
	first := g.NewID()
	if first != "grp-000001" {
		t.Fatalf("first id = %q, want grp-000001", first)
	}
	seen := map[string]struct{}{first: {}}
	for i := 0; i < 100; i++ {
		id := g.NewID()
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate deterministic id %q", id)
		}
		seen[id] = struct{}{}
	}
	// A fresh generator restarts the sequence — the property the 5-run
	// determinism check relies on.
	g2 := NewSequentialIDGenerator("grp-")
	if g2.NewID() != "grp-000001" {
		t.Fatal("fresh generator did not restart the sequence")
	}
}

func TestCorrelationIDContext_OverrideAndReset(t *testing.T) {
	defer UseCorrelationIDContext(nil)

	ctx := WithCorrelationIDGenerator(context.Background(), NewSequentialIDGenerator("x-"))
	UseCorrelationIDContext(ctx)
	if got := NewCorrelationGroupID(); got != "x-000001" {
		t.Fatalf("overridden id = %q, want x-000001", got)
	}
	UseCorrelationIDContext(nil)
	id := NewCorrelationGroupID()
	if len(id) != 12 {
		t.Fatalf("after reset expected 12-char random id, got %q", id)
	}
}
