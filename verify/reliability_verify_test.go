package verify_test

import (
	"context"
	"testing"

	"github.com/rasadov/EcommerceAPI/verify/harness"
	"github.com/stretchr/testify/require"
)

// TestReliabilityScenarios runs the complete local verification suite
// (50x callback concurrency, 50x product event concurrency, compensation
// replay convergence, P95 latency under congestion, shutdown/restart
// recovery) against a fresh temporary data directory.
//
// Run with the race detector for the strongest concurrency guarantee:
//
//	go test -race -count=1 ./verify/... ./pkg/reliability/...
func TestReliabilityScenarios(t *testing.T) {
	if testing.Short() {
		t.Skip("reliability scenarios are end-to-end local scenarios; not run under -short")
	}

	rep, err := harness.RunAll(context.Background(), t.TempDir())
	require.NoError(t, err)

	for _, s := range rep.Scenarios {
		s := s
		t.Run(s.ID, func(t *testing.T) {
			for _, c := range s.Checks {
				if !c.Pass {
					t.Errorf("check %q failed: %s", c.Name, c.Detail)
				}
			}
			if !s.Pass {
				t.Fatalf("scenario %s (%s) failed; summary: %s", s.ID, s.Title, s.Summary)
			}
			for _, l := range s.Lines {
				t.Log(l)
			}
		})
	}
	require.True(t, rep.OK, "all reliability scenarios must pass")
}
