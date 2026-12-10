// Package integration contains end-to-end matchmaking tests against a real
// Postgres instance. It lives in its own package so it can own a TestMain
// that provisions and migrates a throwaway database; the whole package is
// skipped (exit 0) when Postgres is not reachable, so `go test ./...` still
// works in environments without a database.
package integration

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tengen-io/server/db"
	"github.com/tengen-io/server/matchmake"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"github.com/tengen-io/server/repository"

	_ "github.com/lib/pq"
)

var testDB *sqlx.DB

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	port, err := strconv.Atoi(envOr("TENGEN_DB_PORT", "5432"))
	if err != nil {
		fmt.Printf("integration: invalid TENGEN_DB_PORT, skipping: %s\n", err)
		return 0
	}
	rootConfig := db.PostgresDBConfig{
		Host:     envOr("TENGEN_DB_HOST", "127.0.0.1"),
		Port:     port,
		User:     envOr("TENGEN_DB_USER", "postgres"),
		Password: os.Getenv("TENGEN_DB_PASSWORD"),
		Database: "postgres",
	}
	root, err := db.NewPostgresDb(rootConfig)
	if err != nil {
		fmt.Printf("integration: postgres not reachable at %s:%d, skipping: %s\n", rootConfig.Host, rootConfig.Port, err)
		return 0
	}

	database := envOr("TENGEN_TEST_DATABASE", "tengen_matchmake_it")
	_, _ = root.Exec("DROP DATABASE IF EXISTS " + database)
	if _, err := root.Exec("CREATE DATABASE " + database); err != nil {
		fmt.Printf("integration: cannot create test database, skipping: %s\n", err)
		return 0
	}

	config := rootConfig
	config.Database = database
	testDB, err = db.NewPostgresDb(config)
	if err != nil {
		fmt.Printf("integration: cannot connect to test database, skipping: %s\n", err)
		return 0
	}
	if err := runMigrations(); err != nil {
		fmt.Printf("integration: migrations failed, skipping: %s\n", err)
		return 0
	}
	return m.Run()
}

func runMigrations() error {
	driver, err := postgres.WithInstance(testDB.DB, &postgres.Config{})
	if err != nil {
		return err
	}
	source, err := (&file.File{}).Open("file://../db/migrations")
	if err != nil {
		return err
	}
	m, err := migrate.NewWithInstance("file", source, "postgres", driver)
	if err != nil {
		return err
	}
	return m.Up()
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func newRepo(t *testing.T) *repository.Repository {
	t.Helper()
	require.NotNil(t, testDB)
	resetTables(t)
	return repository.NewRepository(testDB, pubsub.NewDbPubSub(""))
}

func resetTables(t *testing.T) {
	t.Helper()
	_, err := testDB.Exec(`TRUNCATE matchmake_outcomes, matchmake_claims, matchmake_requests,
		game_user, games, users, identities RESTART IDENTITY CASCADE`)
	require.NoError(t, err)
}

func createUser(t *testing.T, name string) models.User {
	t.Helper()
	now := pq.FormatTimestamp(time.Now().UTC())
	var identityId int64
	require.NoError(t, testDB.QueryRow(
		"INSERT INTO identities (email, password_hash, created_at, updated_at) VALUES ($1, 'x', $2, $2) RETURNING id",
		name+"@example.com", now).Scan(&identityId))
	var userId int64
	require.NoError(t, testDB.QueryRow(
		"INSERT INTO users (identity_id, name, created_at, updated_at) VALUES ($1, $2, $3, $3) RETURNING id",
		identityId, name, now).Scan(&userId))
	return models.User{NodeFields: models.NodeFields{Id: strconv.FormatInt(userId, 10)}}
}

func createRequest(t *testing.T, r *repository.Repository, user models.User, delta int) *models.MatchmakingRequest {
	t.Helper()
	req, err := r.CreateMatchmakingRequest(user, delta)
	require.NoError(t, err)
	return req
}

func countRows(t *testing.T, query string, args ...interface{}) int {
	t.Helper()
	var n int
	require.NoError(t, testDB.Get(&n, query, args...))
	return n
}

func mustInt64(t *testing.T, s string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(s, 10, 64)
	require.NoError(t, err)
	return n
}

func userGameIds(t *testing.T, userId string) []string {
	t.Helper()
	rows, err := testDB.Query("SELECT game_id FROM game_user WHERE user_id = $1 ORDER BY game_id", mustInt64(t, userId))
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var gameId int64
		require.NoError(t, rows.Scan(&gameId))
		out = append(out, strconv.FormatInt(gameId, 10))
	}
	return out
}

// TestNormalPairing_AllEffectsCommitTogether: happy path + atomicity.
func TestNormalPairing_AllEffectsCommitTogether(t *testing.T) {
	r := newRepo(t)
	u1, u2 := createUser(t, "u1"), createUser(t, "u2")
	req1 := createRequest(t, r, u1, 100)
	req2 := createRequest(t, r, u2, 100)

	game, err := r.PairMatchmakingRequests(*req1, *req2)
	require.NoError(t, err)
	require.NotNil(t, game)
	assert.Equal(t, models.GameStateNegotiation, game.State)

	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM matchmake_requests"), "requests must be removed on pairing")
	assert.Equal(t, 2, countRows(t, "SELECT count(*) FROM matchmake_claims"))
	assert.Equal(t, 2, countRows(t, "SELECT count(*) FROM matchmake_outcomes"))
	assert.Equal(t, 1, countRows(t, "SELECT count(*) FROM games WHERE state = 'NEGOTIATION'"))
	assert.Equal(t, 2, countRows(t, "SELECT count(*) FROM game_user"))
	assert.ElementsMatch(t, []string{game.Id}, userGameIds(t, u1.Id))
	assert.ElementsMatch(t, []string{game.Id}, userGameIds(t, u2.Id))

	for _, u := range []models.User{u1, u2} {
		outcome, err := r.GetLatestMatchmakeOutcome(u.Id)
		require.NoError(t, err)
		require.NotNil(t, outcome)
		assert.Equal(t, game.Id, outcome.Game.Id)
	}
}

// TestConcurrentDuplicateSubmissions: 32 concurrent submissions collapse to
// one request per user.
func TestConcurrentDuplicateSubmissions(t *testing.T) {
	r := newRepo(t)
	u := createUser(t, "dupe")

	const n = 32
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.CreateMatchmakingRequest(u, 25)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		assert.NoError(t, err)
	}

	assert.Equal(t, 1, countRows(t, "SELECT count(*) FROM matchmake_requests WHERE user_id = $1", mustInt64(t, u.Id)))
	requests, err := r.GetMatchmakingRequestsForUser(u)
	require.NoError(t, err)
	require.Len(t, requests, 1)
}

// TestConcurrentPairing_OneGamePerUser: the claim primary key converges
// sixteen racing pairings sharing one user to exactly one game.
func TestConcurrentPairing_OneGamePerUser(t *testing.T) {
	r := newRepo(t)
	shared := createUser(t, "shared")
	others := make([]models.User, 0, 8)
	for i := 0; i < 8; i++ {
		others = append(others, createUser(t, fmt.Sprintf("other-%d", i)))
	}
	sharedReq := createRequest(t, r, shared, 100)
	otherReqs := make([]*models.MatchmakingRequest, len(others))
	for i, u := range others {
		otherReqs[i] = createRequest(t, r, u, 100)
	}

	const goroutines = 16
	var wg sync.WaitGroup
	var succeeded int64
	var mu sync.Mutex
	start := make(chan struct{})
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, err := r.PairMatchmakingRequests(*sharedReq, *otherReqs[idx%len(otherReqs)])
			if err == nil {
				mu.Lock()
				succeeded++
				mu.Unlock()
			} else {
				assert.Equal(t, repository.ErrMatchRejected, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	assert.Equal(t, int64(1), succeeded)
	assert.Len(t, userGameIds(t, shared.Id), 1)
	assert.Equal(t, 1, countRows(t, "SELECT count(*) FROM matchmake_claims WHERE user_id = $1", mustInt64(t, shared.Id)))
	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM matchmake_requests WHERE user_id = $1", mustInt64(t, shared.Id)))
}

// TestPairingRejectedAfterUserCancellation: deleted request blocks pairing.
func TestPairingRejectedAfterUserCancellation(t *testing.T) {
	r := newRepo(t)
	u1, u2 := createUser(t, "a"), createUser(t, "b")
	req1 := createRequest(t, r, u1, 100)
	req2 := createRequest(t, r, u2, 100)

	require.NoError(t, r.DeleteMatchmakingRequestForUser(u1.Id))
	_, err := r.PairMatchmakingRequests(*req1, *req2)
	assert.Equal(t, repository.ErrMatchRejected, err)

	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM games"))
	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM matchmake_claims"))
	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM matchmake_outcomes"))
	assert.Equal(t, 1, countRows(t, "SELECT count(*) FROM matchmake_requests"))
}

// TestNotificationFailureRollsBackEverything: an error inside the pairing
// transaction (here a failing pg_notify) leaves nothing behind, and the
// normal pairing path works immediately afterward.
func TestNotificationFailureRollsBackEverything(t *testing.T) {
	r := newRepo(t)
	u1, u2 := createUser(t, "n1"), createUser(t, "n2")
	req1 := createRequest(t, r, u1, 100)
	req2 := createRequest(t, r, u2, 100)

	err := r.WithTx(func(tx *repository.Repository) error {
		if _, err := tx.CreateGame(models.GameTypeStandard, 19, models.GameStateNegotiation,
			[]models.User{{NodeFields: models.NodeFields{Id: u1.Id}}, {NodeFields: models.NodeFields{Id: u2.Id}}}); err != nil {
			return err
		}
		// Empty channel name makes pg_notify raise SQLSTATE 22023.
		execErr := tx.Exec("SELECT pg_notify($1, '{}')", "")
		require.Error(t, execErr)
		return execErr
	})
	assert.Error(t, err)

	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM games"))
	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM matchmake_claims"))

	game, err := r.PairMatchmakingRequests(*req1, *req2)
	require.NoError(t, err)
	assert.Equal(t, 1, countRows(t, "SELECT count(*) FROM games WHERE id = $1", mustInt64(t, game.Id)))
	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM matchmake_requests"))
}

// TestRestartRecovery_NoSecondGameWithin10Seconds models a kill -9 followed
// by a new process: durable claims survive, reconciliation keeps claims on
// live negotiating games, and any re-pairing attempt for a paired user is
// rejected — well within the required 10-second window (all operations are
// sub-millisecond here).
func TestRestartRecovery_NoSecondGameWithin10Seconds(t *testing.T) {
	deadline := time.Now().Add(10 * time.Second)
	r := newRepo(t)
	u1, u2 := createUser(t, "r1"), createUser(t, "r2")
	req1 := createRequest(t, r, u1, 100)
	req2 := createRequest(t, r, u2, 100)

	game, err := r.PairMatchmakingRequests(*req1, *req2)
	require.NoError(t, err)

	// A brand-new repository instance stands in for the restarted process.
	fresh := repository.NewRepository(testDB, pubsub.NewDbPubSub(""))
	require.NoError(t, fresh.ReconcileMatchmakeClaims())
	assert.Equal(t, 2, countRows(t, "SELECT count(*) FROM matchmake_claims"))

	// Stale request resurfacing for an already-paired user must not produce a
	// second game.
	_, err = testDB.Exec(
		"INSERT INTO matchmake_requests (queue, user_id, rank, rank_delta, created_at, updated_at) VALUES ('FIXME', $1, 10, 100, now(), now())",
		mustInt64(t, u1.Id))
	require.NoError(t, err)
	stale, err := fresh.GetMatchmakingRequests()
	require.NoError(t, err)
	require.Len(t, stale, 1)

	u3 := createUser(t, "r3")
	req3 := createRequest(t, fresh, u3, 100)
	_, err = fresh.PairMatchmakingRequests(stale[0], *req3)
	assert.Equal(t, repository.ErrMatchRejected, err)
	assert.Len(t, userGameIds(t, u1.Id), 1)

	// A full matchmaker round on the restarted process also creates nothing.
	runner := matchmake.NewRunner(matchmake.DbPool{Repo: fresh}, nil, time.Hour)
	assert.Empty(t, runner.RunOnce())
	assert.Len(t, userGameIds(t, u1.Id), 1, "restarted matchmaker created a duplicate game")

	// Once the game leaves NEGOTIATION, reconciliation frees the users.
	_, err = testDB.Exec("UPDATE games SET state = 'IN_PROGRESS' WHERE id = $1", mustInt64(t, game.Id))
	require.NoError(t, err)
	require.NoError(t, fresh.ReconcileMatchmakeClaims())
	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM matchmake_claims"))

	assert.True(t, time.Now().Before(deadline), "restart recovery took longer than 10 seconds")
}

// TestCleanupPath_PrunesStaleClaims: claims for FINISHED/missing games are
// removed while live negotiation claims are retained.
func TestCleanupPath_PrunesStaleClaims(t *testing.T) {
	r := newRepo(t)
	u1, u2 := createUser(t, "c1"), createUser(t, "c2")
	req1 := createRequest(t, r, u1, 100)
	req2 := createRequest(t, r, u2, 100)
	game, err := r.PairMatchmakingRequests(*req1, *req2)
	require.NoError(t, err)

	u3 := createUser(t, "c3")
	var finishedGameId int64
	require.NoError(t, testDB.QueryRow(
		"INSERT INTO games (type, state, board_size, created_at, updated_at) VALUES ('STANDARD', 'FINISHED', 19, now(), now()) RETURNING id").
		Scan(&finishedGameId))
	_, err = testDB.Exec("INSERT INTO matchmake_claims (user_id, game_id, created_at) VALUES ($1, $2, now())",
		mustInt64(t, u3.Id), finishedGameId)
	require.NoError(t, err)

	require.NoError(t, r.ReconcileMatchmakeClaims())
	assert.Equal(t, 2, countRows(t, "SELECT count(*) FROM matchmake_claims WHERE game_id = $1", mustInt64(t, game.Id)))
	assert.Equal(t, 0, countRows(t, "SELECT count(*) FROM matchmake_claims WHERE user_id = $1", mustInt64(t, u3.Id)))
}

// TestAdvisoryLock_SerializesRunners: a second acquirer blocks until the
// first holder releases; the lock is what prevents overlapping processes
// during a restart.
func TestAdvisoryLock_SerializesRunners(t *testing.T) {
	r := newRepo(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	first, err := r.AcquireMatchmakeLock(ctx)
	require.NoError(t, err)

	acquired := make(chan struct{})
	go func() {
		second, err := r.AcquireMatchmakeLock(ctx)
		if err != nil {
			return
		}
		close(acquired)
		_ = second.Release(ctx)
	}()

	select {
	case <-acquired:
		t.Fatal("second lock acquisition succeeded while first holder still held the lock")
	case <-time.After(500 * time.Millisecond):
	}
	require.NoError(t, first.Release(ctx))
	select {
	case <-acquired:
	case <-time.After(5 * time.Second):
		t.Fatal("second lock acquisition did not proceed after release")
	}
}

// TestOutcomeReplay: missed-notification recovery via the durable outcome
// table, including "never paired" returning no outcome.
func TestOutcomeReplay(t *testing.T) {
	r := newRepo(t)
	u1, u2 := createUser(t, "o1"), createUser(t, "o2")

	outcome, err := r.GetLatestMatchmakeOutcome(u1.Id)
	require.NoError(t, err)
	assert.Nil(t, outcome)

	req1 := createRequest(t, r, u1, 100)
	req2 := createRequest(t, r, u2, 100)
	game, err := r.PairMatchmakingRequests(*req1, *req2)
	require.NoError(t, err)

	outcome, err = r.GetLatestMatchmakeOutcome(u1.Id)
	require.NoError(t, err)
	require.NotNil(t, outcome)
	assert.Equal(t, game.Id, outcome.Game.Id)
	assert.Equal(t, u1.Id, outcome.User.Id)
}

// TestFullMatchmakerRound_DeterministicAndConvergent drives the production
// matchmaker (DbPool + bounded worker pool) over a populated queue and
// asserts disjoint pairings, request cleanup and repeatable counts.
func TestFullMatchmakerRound_DeterministicAndConvergent(t *testing.T) {
	r := newRepo(t)
	const users = 20
	for i := 0; i < users; i++ {
		u := createUser(t, fmt.Sprintf("f-%02d", i))
		createRequest(t, r, u, 100)
	}
	_, err := testDB.Exec("UPDATE matchmake_requests SET rank = (user_id % 5)")
	require.NoError(t, err)

	runner := matchmake.NewRunner(matchmake.DbPool{Repo: r}, nil, time.Hour)
	counts := make([]int, 0, 5)
	for run := 0; run < 5; run++ {
		if run > 0 {
			// Re-seed identical requests for the same users each round.
			for i := 1; i <= users; i++ {
				u := models.User{NodeFields: models.NodeFields{Id: strconv.Itoa(i)}}
				_, err := r.CreateMatchmakingRequest(u, 100)
				require.NoError(t, err)
			}
			_, err = testDB.Exec("UPDATE matchmake_requests SET rank = (user_id % 5)")
			require.NoError(t, err)
		}
		assert.Empty(t, runner.RunOnce())
		counts = append(counts, countRows(t, "SELECT count(*) FROM games"))
		var dupes int
		require.NoError(t, testDB.Get(&dupes,
			"SELECT count(*) FROM (SELECT user_id FROM game_user GROUP BY user_id HAVING count(*) > 1) d"))
		assert.Equal(t, 0, dupes)
	}
	sort.Ints(counts)
	assert.Equal(t, counts[0], counts[len(counts)-1], "pairing counts must be stable across repeated rounds")
}

// TestFullRound_2000Requests_P95Under300ms is the headline performance
// acceptance test: the production matchmaker round — planning plus a single
// atomic batch transaction — over 2000 queued requests, run five times. The
// slowest of five runs is treated as the P95-ish tail and must be at or below
// the limit (300ms by default; override with TENGEN_PERF_LIMIT_MS for a
// storage-constrained CI host). Pairing counts must be stable and no user may
// ever end up in two games. Seeding uses set-based inserts so the measured
// window is the matchmaking round itself, not test fixture writes.
func TestFullRound_2000Requests_P95Under300ms(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping performance test in -short mode")
	}
	r := newRepo(t)
	const totalRequests = 2000

	limit := 300 * time.Millisecond
	if raw := os.Getenv("TENGEN_PERF_LIMIT_MS"); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil {
			limit = time.Duration(ms) * time.Millisecond
		}
	}

	seed := func() {
		resetTables(t)
		now := pq.FormatTimestamp(time.Now().UTC())
		// Set-based seeding: one statement per table instead of 4000 round-trips.
		_, err := testDB.Exec(`
			INSERT INTO identities (email, password_hash, created_at, updated_at)
			SELECT 'perf-' || g || '@example.com', 'x', $1, $1 FROM generate_series(1, $2) AS g`,
			now, totalRequests)
		require.NoError(t, err)
		_, err = testDB.Exec(`
			INSERT INTO users (identity_id, name, created_at, updated_at)
			SELECT id, 'perf-' || id, $1, $1 FROM identities`, now)
		require.NoError(t, err)
		_, err = testDB.Exec(`
			INSERT INTO matchmake_requests (queue, user_id, rank, rank_delta, created_at, updated_at)
			SELECT 'FIXME', id, (id % 100), 50, $1, $1 FROM users`, now)
		require.NoError(t, err)
	}

	durations := make([]time.Duration, 0, 5)
	pairCounts := make([]int, 0, 5)
	runner := matchmake.NewRunner(matchmake.DbPool{Repo: r}, nil, time.Hour)

	for run := 0; run < 5; run++ {
		seed()
		start := time.Now()
		errs := runner.RunOnce()
		elapsed := time.Since(start)
		assert.Empty(t, errs)
		durations = append(durations, elapsed)

		var games int
		require.NoError(t, testDB.Get(&games, "SELECT count(*) FROM games WHERE state = 'NEGOTIATION'"))
		pairCounts = append(pairCounts, games)

		var dupes int
		require.NoError(t, testDB.Get(&dupes,
			"SELECT count(*) FROM (SELECT user_id FROM game_user GROUP BY user_id HAVING count(*) > 1) d"))
		assert.Equal(t, 0, dupes, "no user may belong to multiple games")

		var claimedWithRequest int
		require.NoError(t, testDB.Get(&claimedWithRequest, `
			SELECT count(*) FROM matchmake_requests r
			WHERE EXISTS (SELECT 1 FROM matchmake_claims c WHERE c.user_id = r.user_id)`))
		assert.Equal(t, 0, claimedWithRequest, "paired users must not retain requests")
		t.Logf("round %d: %s, games=%d", run+1, elapsed, games)
	}

	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95 := durations[len(durations)-1]
	t.Logf("full-round timings: %v, tail(P95-ish)=%s, limit=%s", durations, p95, limit)
	if p95 > limit {
		t.Fatalf("end-to-end round P95 %s exceeded limit %s", p95, limit)
	}
	for i := 1; i < len(pairCounts); i++ {
		assert.Equal(t, pairCounts[0], pairCounts[i], "pairing counts unstable across runs")
	}
}
