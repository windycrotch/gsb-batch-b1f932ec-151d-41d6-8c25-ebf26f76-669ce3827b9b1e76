package matchmake

import (
	"fmt"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/tengen-io/server/models"
)

type inMemoryPool struct {
	mu         sync.Mutex
	pool       []models.MatchmakingRequest
	committed  []models.MatchPair
	reconciled int
	failNext   bool
}

func (p *inMemoryPool) requests() ([]models.MatchmakingRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]models.MatchmakingRequest, len(p.pool))
	copy(out, p.pool)
	return out, nil
}

func (p *inMemoryPool) commitBatch(pairs []models.MatchPair) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failNext {
		p.failNext = false
		return 0, fmt.Errorf("simulated commit failure")
	}
	p.committed = append(p.committed, pairs...)
	return len(pairs), nil
}

func (p *inMemoryPool) reconcile() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reconciled++
	return nil
}

func testMatchmaker(p pool) *matchmaker {
	return newMatchmaker(p, nil, time.Second)
}

// r builds a request. id is the request id, user is the owning user id.
func r(id int64, user int, rank, delta int) models.MatchmakingRequest {
	return models.MatchmakingRequest{
		NodeFields: models.NodeFields{Id: strconv.FormatInt(id, 10)},
		Queue:      "",
		User:       models.User{NodeFields: models.NodeFields{Id: strconv.Itoa(user)}},
		Rank:       rank,
		Delta:      delta,
	}
}

func pairUsers(matches []match) [][2]string {
	out := make([][2]string, 0, len(matches))
	for _, m := range matches {
		a, b := m.i.User.Id, m.j.User.Id
		if a > b {
			a, b = b, a
		}
		out = append(out, [2]string{a, b})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

func Test_tick_normalPairing(t *testing.T) {
	pool := &inMemoryPool{pool: []models.MatchmakingRequest{r(1, 1, 5, 3), r(2, 2, 3, 3)}}
	m := testMatchmaker(pool)

	matches, err := m.tick()
	assert.NoError(t, err)
	assert.Equal(t, [][2]string{{"1", "2"}}, pairUsers(matches))
}

func Test_tick_outsideDeltaNotPaired(t *testing.T) {
	// Rank gap of 10, each side only accepts gaps below 3.
	pool := &inMemoryPool{pool: []models.MatchmakingRequest{r(1, 1, 0, 3), r(2, 2, 10, 3)}}
	m := testMatchmaker(pool)

	matches, err := m.tick()
	assert.NoError(t, err)
	assert.Empty(t, matches)
}

func Test_tick_deltaMustHoldForBothSides(t *testing.T) {
	// Gap 4: acceptable for player 1 (delta 5), rejected by player 2 (delta 3).
	pool := &inMemoryPool{pool: []models.MatchmakingRequest{r(1, 1, 0, 5), r(2, 2, 4, 3)}}
	m := testMatchmaker(pool)

	matches, err := m.tick()
	assert.NoError(t, err)
	assert.Empty(t, matches)
}

func Test_runOnce_commitsBatchAndReconciles(t *testing.T) {
	pool := &inMemoryPool{pool: []models.MatchmakingRequest{r(1, 1, 5, 10), r(2, 2, 6, 10)}}
	m := testMatchmaker(pool)

	errs := m.runOnce()
	assert.Empty(t, errs)
	assert.Len(t, pool.committed, 1, "the round must hand its plan to the batch committer")
	assert.Equal(t, 1, pool.reconciled, "every round runs claim reconciliation")
}

func Test_runOnce_emptyPoolStillReconciles(t *testing.T) {
	pool := &inMemoryPool{pool: nil}
	m := testMatchmaker(pool)

	errs := m.runOnce()
	assert.Empty(t, errs)
	assert.Empty(t, pool.committed)
	assert.Equal(t, 1, pool.reconciled)
}

func Test_runOnce_commitFailureSurfacedButDoesNotPanic(t *testing.T) {
	pool := &inMemoryPool{
		pool:     []models.MatchmakingRequest{r(1, 1, 5, 10), r(2, 2, 6, 10)},
		failNext: true,
	}
	m := testMatchmaker(pool)

	errs := m.runOnce()
	assert.Len(t, errs, 1, "a failed batch commit must be reported, not swallowed")
	assert.Empty(t, pool.committed)
	// Reconciliation still runs so bookkeeping can converge after failure.
	assert.Equal(t, 1, pool.reconciled)
}

func Test_tick_eachRequestPairedAtMostOnce(t *testing.T) {
	// Four mutually eligible requests: must produce exactly two disjoint pairs.
	pool := &inMemoryPool{pool: []models.MatchmakingRequest{
		r(1, 1, 5, 10),
		r(2, 2, 5, 10),
		r(3, 3, 5, 10),
		r(4, 4, 5, 10),
	}}
	m := testMatchmaker(pool)

	matches, err := m.tick()
	assert.NoError(t, err)
	assert.Len(t, matches, 2)

	seenUsers := make(map[string]int)
	for _, pair := range matches {
		seenUsers[pair.i.User.Id]++
		seenUsers[pair.j.User.Id]++
	}
	assert.Len(t, seenUsers, 4)
	for user, count := range seenUsers {
		assert.Equal(t, 1, count, "user %s appears in more than one pair", user)
	}
}

func Test_tick_nearestRankWins(t *testing.T) {
	// Player 1 at rank 5 should take the rank-6 neighbor rather than rank 9,
	// even though all three are within delta.
	pool := &inMemoryPool{pool: []models.MatchmakingRequest{
		r(1, 1, 5, 10),
		r(2, 2, 6, 10),
		r(3, 3, 9, 10),
	}}
	m := testMatchmaker(pool)

	matches, err := m.tick()
	assert.NoError(t, err)
	assert.Equal(t, [][2]string{{"1", "2"}}, pairUsers(matches))
}

func Test_tick_deterministicAcrossRuns(t *testing.T) {
	// Identical input over repeated runs must yield identical pairings; the
	// (rank, id) sort order removes map-iteration style nondeterminism.
	base := []models.MatchmakingRequest{
		r(1, 1, 5, 10), r(2, 2, 7, 10), r(3, 3, 6, 10),
		r(4, 4, 20, 10), r(5, 5, 22, 10), r(6, 6, 100, 5),
	}

	var previous [][2]string
	for run := 0; run < 5; run++ {
		pool := &inMemoryPool{pool: append([]models.MatchmakingRequest(nil), base...)}
		m := testMatchmaker(pool)
		matches, err := m.tick()
		assert.NoError(t, err)
		current := pairUsers(matches)
		if run > 0 {
			assert.Equal(t, previous, current, "run %d produced different pairings", run)
		}
		previous = current
	}
	assert.NotEmpty(t, previous)
}

// Test_tick_2000RequestsP95 measures the acceptance criterion: a single
// matchmaking run over 2000 queued requests must have P95 latency at or below
// 300ms, and repeated runs must return the same number of pairings.
func Test_tick_2000RequestsP95(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping performance test in -short mode")
	}

	requests := make([]models.MatchmakingRequest, 0, 2000)
	for i := 0; i < 2000; i++ {
		// Ranks spread 0..199, generous delta so almost everyone pairs; the
		// odd unpaired tail is expected and asserted separately.
		requests = append(requests, r(int64(i+1), i+1, i%200, 50))
	}

	const iterations = 50
	durations := make([]time.Duration, 0, iterations)
	pairCounts := make([]int, 0, iterations)

	for run := 0; run < iterations; run++ {
		pool := &inMemoryPool{pool: append([]models.MatchmakingRequest(nil), requests...)}
		m := testMatchmaker(pool)

		start := time.Now()
		matches, err := m.tick()
		durations = append(durations, time.Since(start))
		assert.NoError(t, err)
		pairCounts = append(pairCounts, len(matches))
	}

	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95Index := iterations * 95 / 100
	p95 := durations[p95Index]
	t.Logf("2000-request tick: P50=%s P95=%s max=%s", durations[iterations/2], p95, durations[iterations-1])
	if p95 > 300*time.Millisecond {
		t.Fatalf("P95 matchmaking run %s exceeded 300ms", p95)
	}

	for i := 1; i < len(pairCounts); i++ {
		assert.Equal(t, pairCounts[0], pairCounts[i], "pairing count unstable across runs")
	}
}
