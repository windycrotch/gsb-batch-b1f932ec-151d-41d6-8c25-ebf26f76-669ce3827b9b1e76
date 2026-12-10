package matchmake

import (
	"context"
	"log"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/tengen-io/server/db"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"github.com/tengen-io/server/repository"
)

// pool abstracts everything one matchmaking run needs. The production
// implementation is backed by Postgres (DbPool); tests substitute an
// in-memory implementation to exercise the pairing logic deterministically.
type pool interface {
	requests() ([]models.MatchmakingRequest, error)
	// commitBatch applies every planned pair of one round as a single atomic
	// unit and returns how many pairs were actually committed. Pairs whose
	// requests vanished or whose users are already in a negotiating game are
	// skipped inside the transaction rather than failing the round.
	commitBatch(pairs []models.MatchPair) (int, error)
	reconcile() error
}

// Pool is the exported view of the matchmaking storage abstraction. Only the
// production DbPool is intended to implement it; the alias keeps the concrete
// method set in one place while giving external packages a named type.
type Pool = pool

// runLock serializes matchmaking runs across all processes. In production it
// is a Postgres session-level advisory lock that the database releases
// automatically if the process is killed.
type runLock interface {
	acquire(ctx context.Context) error
	release(ctx context.Context) error
}

// RunLock is the exported view of the cross-process matchmaking lock.
type RunLock = runLock

type DbPool struct {
	Repo *repository.Repository
}

func (p DbPool) requests() ([]models.MatchmakingRequest, error) {
	return p.Repo.GetMatchmakingRequests()
}

func (p DbPool) reconcile() error {
	return p.Repo.ReconcileMatchmakeClaims()
}

// commitBatch commits the whole round in one transaction. A rejected round
// caused purely by concurrent state (a request deleted by its owner, a user
// already paired) is normal: the repository filters those pairs inside the
// transaction and commits the rest, so this returns the committed count.
func (p DbPool) commitBatch(pairs []models.MatchPair) (int, error) {
	games, err := p.Repo.PairMatchmakingBatch(pairs)
	if err == repository.ErrMatchRejected {
		log.Printf("matchmaking batch rejected by database, round will retry")
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	for _, g := range games {
		log.Printf("matched: created negotiating game %s", g.Id)
	}
	return len(games), nil
}

type dbRunLock struct {
	repo *repository.Repository
	l    *repository.MatchmakeLock
}

func (l *dbRunLock) acquire(ctx context.Context) error {
	held, err := l.repo.AcquireMatchmakeLock(ctx)
	if err != nil {
		return err
	}
	l.l = held
	return nil
}

func (l *dbRunLock) release(ctx context.Context) error {
	err := l.l.Release(ctx)
	l.l = nil
	return err
}

type match struct {
	i models.MatchmakingRequest
	j models.MatchmakingRequest
}

type matchmaker struct {
	pool         pool
	lock         runLock
	tickInterval time.Duration
}

func newMatchmaker(p pool, lock runLock, tick time.Duration) *matchmaker {
	return &matchmaker{
		pool:         p,
		lock:         lock,
		tickInterval: tick,
	}
}

// NewRunner builds a matchmaker for external use (integration tests). Pass a
// nil lock when the caller does not need cross-process serialization (the
// production Start path always supplies the database advisory lock).
func NewRunner(p Pool, lock RunLock, tick time.Duration) Runner {
	return newMatchmaker(p, lock, tick)
}

// Runner is the externally observable behavior of a matchmaker: one complete
// matchmaking round plus the blocking process loop.
type Runner interface {
	// RunOnce plans and commits a single matchmaking round and returns any
	// commit errors.
	RunOnce() []error
	// Run takes the lock and executes rounds until ctx is canceled.
	Run(ctx context.Context)
}

// RunOnce implements Runner by delegating to the internal round logic.
func (m *matchmaker) RunOnce() []error { return m.runOnce() }

// Run implements Runner by delegating to the internal loop.
func (m *matchmaker) Run(ctx context.Context) { m.run(ctx) }

// run is the process entry point: take the global lock, reconcile startup
// state, then execute rounds forever.
func (m *matchmaker) run(ctx context.Context) {
	if m.lock != nil {
		// Blocks while another matchmaker (e.g. an old process that has not
		// fully exited during a restart) holds the lock. When that process
		// dies Postgres hands the lock over, so there is never more than one
		// active matchmaker even across a kill -9 / restart cycle.
		log.Println("acquiring matchmaking run lock")
		if err := m.lock.acquire(ctx); err != nil {
			log.Fatalf("could not acquire matchmaking run lock: %s", err)
		}
		defer m.lock.release(ctx)
		log.Println("matchmaking run lock acquired")
	}

	// Startup recovery: drop claims left behind by games that have left the
	// NEGOTIATION state while we were down. Claims attached to live
	// negotiating games survive — they keep protecting their users from a
	// duplicate game.
	if err := m.pool.reconcile(); err != nil {
		log.Printf("startup claim reconciliation failed: %s", err)
	}

	ticker := time.NewTicker(m.tickInterval)
	defer ticker.Stop()

	for {
		m.runOnce()
		select {
		case <-ctx.Done():
			log.Println("matchmaker shutting down")
			return
		case <-ticker.C:
		}
	}
}

// runOnce executes a single matchmaking round: plan the pairings, commit the
// whole plan in one atomic transaction, then reconcile claim bookkeeping. It
// is split out of run() so the round behavior is testable without the
// infinite loop.
func (m *matchmaker) runOnce() []error {
	log.Println("starting matchmaking run...")
	start := time.Now()

	planned, err := m.tick()
	if err != nil {
		log.Printf("error in matchmaking run: %s", err)
		return []error{err}
	}
	log.Printf("matchmaking done. planned pairs: %d", len(planned))

	errs := make([]error, 0)
	if len(planned) > 0 {
		pairs := make([]models.MatchPair, len(planned))
		for idx, p := range planned {
			pairs[idx] = models.MatchPair{A: p.i, B: p.j}
		}
		committed, err := m.pool.commitBatch(pairs)
		if err != nil {
			// The transaction either fully committed or fully rolled back, so
			// a failure leaves no partial state; surviving requests are
			// retried on the next round.
			log.Printf("error committing matchmaking batch: %s", err)
			errs = append(errs, err)
		} else {
			log.Printf("committed %d of %d planned pairs", committed, len(planned))
		}
	}

	if err := m.pool.reconcile(); err != nil {
		log.Printf("claim reconciliation failed: %s", err)
		errs = append(errs, err)
	}

	log.Printf("elapsed: %dms", time.Since(start)/time.Millisecond)
	return errs
}

// tick computes a pairing plan for the current request pool.
//
// The pool is sorted once by (rank, id) — O(n log n) — and then scanned
// linearly: each still-unpaired request is paired with its nearest
// available neighbor that satisfies both players' rank deltas. Sorting makes
// "nearest" an adjacent scan instead of the previous O(n^2) all-pairs
// search (which, at 2000 requests, performed four million comparisons and a
// sort per request). Ordering by id as a tie breaker keeps results fully
// deterministic, so repeated runs over identical input produce identical
// pairings.
func (m *matchmaker) tick() ([]match, error) {
	requests, err := m.pool.requests()
	if err != nil {
		return nil, err
	}

	sort.SliceStable(requests, func(a, b int) bool {
		if requests[a].Rank != requests[b].Rank {
			return requests[a].Rank < requests[b].Rank
		}
		return requests[a].Id < requests[b].Id
	})

	used := make([]bool, len(requests))
	matches := make([]match, 0)

	for i := 0; i < len(requests); i++ {
		if used[i] {
			continue
		}
		r1 := requests[i]

		// Nearest eligible partner: closest rank first (adjacency in sorted
		// order), smallest id on ties.
		partner := -1
		for j := i + 1; j < len(requests); j++ {
			if used[j] {
				continue
			}
			r2 := requests[j]
			delta := abs(r1.Rank - r2.Rank)
			if delta < r1.Delta && delta < r2.Delta {
				partner = j
				break
			}
			// Sorted order means ranks only grow; once the gap exceeds r1's
			// own delta no later candidate can be eligible either.
			if r2.Rank-r1.Rank >= r1.Delta {
				break
			}
		}

		if partner >= 0 {
			used[i] = true
			used[partner] = true
			matches = append(matches, match{r1, requests[partner]})
		}
	}

	return matches, nil
}

func Start() {
	repo := makeRepo()
	pool := DbPool{Repo: repo}

	log.Printf("starting matchmaker")
	tickTimeStr := os.Getenv("TENGEN_MATCHMAKE_TICK_TIME_MS")
	tickTimeMs, err := strconv.Atoi(tickTimeStr)
	if err != nil {
		log.Fatalf("Could not parse TENGEN_MATCHMAKE_TICK_TIME_MS")
	}
	tickTime := time.Duration(tickTimeMs) * time.Millisecond

	m := newMatchmaker(pool, &dbRunLock{repo: repo}, tickTime)
	m.run(context.Background())
}

func abs(n int) int {
	if n < 0 {
		return -1 * n
	}
	return n
}

func makeRepo() *repository.Repository {
	port, err := strconv.Atoi(os.Getenv("TENGEN_DB_PORT"))
	if err != nil {
		log.Fatal("Cold not parse TENGEN_DB_PORT")
	}

	config := db.PostgresDBConfig{
		Host:     os.Getenv("TENGEN_DB_HOST"),
		Port:     port,
		User:     os.Getenv("TENGEN_DB_USER"),
		Database: os.Getenv("TENGEN_DB_DATABASE"),
		Password: os.Getenv("TENGEN_DB_PASSWORD"),
	}

	dbHandle, err := db.NewPostgresDb(config)
	if err != nil {
		log.Fatal("Unable to connect to DB.", err)
	}
	ps := pubsub.NewDbPubSub(config.Url())

	return repository.NewRepository(dbHandle, ps)
}
