package repository

import (
	"database/sql"
	"errors"
	"fmt"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/tengen-io/server/models"
	"github.com/tengen-io/server/pubsub"
	"strconv"
	"time"
)

// ErrMatchRejected is returned when an atomic pairing cannot be committed
// because a precondition observed by the matchmaking tick no longer holds in
// the database: one of the requests was concurrently removed, or one of the
// users already belongs to a negotiating game. The caller can safely skip the
// pair and continue; no partial side effects survive because every check and
// write happens inside one transaction.
var ErrMatchRejected = errors.New("match rejected: request removed or user already in a negotiating game")

func isUniqueViolation(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "23505"
}

func scanMatchmakingRequest(row interface {
	Scan(dest ...interface{}) error
}) (models.MatchmakingRequest, error) {
	var request models.MatchmakingRequest
	var userId int64
	if err := row.Scan(&request.Id, &userId, &request.Rank, &request.Delta, &request.CreatedAt, &request.UpdatedAt); err != nil {
		return models.MatchmakingRequest{}, err
	}
	request.User.Id = strconv.FormatInt(userId, 10)
	return request, nil
}

const matchmakingRequestColumns = "id, user_id, rank, rank_delta, created_at, updated_at"

func (r *Repository) GetMatchmakingRequests() ([]models.MatchmakingRequest, error) {
	rows, err := r.queryer().Query("SELECT " + matchmakingRequestColumns + " FROM matchmake_requests ORDER BY id")
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	requests := make([]models.MatchmakingRequest, 0)
	for rows.Next() {
		request, err := scanMatchmakingRequest(rows)
		if err != nil {
			return nil, err
		}
		requests = append(requests, request)
	}

	return requests, nil
}

func (r *Repository) GetMatchmakingRequestsForUser(user models.User) ([]models.MatchmakingRequest, error) {
	userId, err := strconv.ParseInt(user.Id, 10, 64)
	if err != nil {
		return nil, err
	}

	rows, err := r.queryer().Query("SELECT "+matchmakingRequestColumns+" FROM matchmake_requests WHERE user_id = $1 ORDER BY id", userId)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	requests := make([]models.MatchmakingRequest, 0)
	for rows.Next() {
		request, err := scanMatchmakingRequest(rows)
		if err != nil {
			return nil, err
		}

		requests = append(requests, request)
	}

	return requests, nil
}

// CreateMatchmakingRequest enqueues a matchmaking request for user. The
// matchmake_requests UNIQUE(user_id) constraint makes concurrent duplicate
// submissions idempotent: instead of failing or creating a second row, the
// existing request is refreshed with the new delta and timestamp and
// returned. A user who already belongs to a negotiating game is blocked by
// matchmake_claims, also surfaced as ErrMatchRejected.
func (r *Repository) CreateMatchmakingRequest(user models.User, delta int) (*models.MatchmakingRequest, error) {
	now := time.Now().UTC()
	ts := pq.FormatTimestamp(now)

	userId, err := strconv.ParseInt(user.Id, 10, 64)
	if err != nil {
		return nil, err
	}

	row := r.queryer().QueryRowx(
		`INSERT INTO matchmake_requests (queue, user_id, rank, rank_delta, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $5)
		 ON CONFLICT (user_id) DO UPDATE SET rank_delta = EXCLUDED.rank_delta, updated_at = EXCLUDED.updated_at
		 RETURNING `+matchmakingRequestColumns,
		"FIXME", userId, 10, delta, ts,
	)

	request, err := scanMatchmakingRequest(row)
	if err != nil {
		if isUniqueViolation(err) {
			// FK into matchmake_claims: user is already in a negotiating game.
			return nil, ErrMatchRejected
		}
		return nil, err
	}

	request.Queue = "FIXME"
	return &request, nil
}

func (r *Repository) DeleteMatchmakingRequest(request models.MatchmakingRequest) error {
	id, err := strconv.ParseInt(request.Id, 10, 64)
	if err != nil {
		return err
	}
	_, err = r.execer().Exec("DELETE FROM matchmake_requests WHERE id = $1", id)
	return err
}

// DeleteMatchmakingRequestForUser removes whatever request a user currently
// has queued (there is at most one thanks to the table constraint). Used by
// cancellation paths so a request deleted by its owner can never be paired.
func (r *Repository) DeleteMatchmakingRequestForUser(userId string) error {
	id, err := strconv.ParseInt(userId, 10, 64)
	if err != nil {
		return err
	}
	_, err = r.execer().Exec("DELETE FROM matchmake_requests WHERE user_id = $1", id)
	return err
}

// PairMatchmakingRequests commits a single pairing atomically. Within one
// transaction it:
//
//  1. locks and re-reads both requests with SELECT ... FOR UPDATE SKIP LOCKED
//     (a request removed by the user, or already taken by another pairing
//     transaction, is simply absent),
//  2. inserts per-user claims into matchmake_claims — the PK guarantees at
//     most one negotiating game per user even under races or restarts,
//  3. creates the negotiating game and its player edges,
//  4. deletes both requests,
//  5. durably records each user's pairing outcome for re-subscription
//     recovery,
//  6. enqueues both "matched" pg_notify events.
//
// Any failure rolls the entire transaction back: game, claims, cleanup and
// notifications therefore all take effect together or not at all.
func (r *Repository) PairMatchmakingRequests(a, b models.MatchmakingRequest) (*models.Game, error) {
	var game *models.Game

	err := r.withTx(func(tx *Repository) error {
		idA, err := strconv.ParseInt(a.Id, 10, 64)
		if err != nil {
			return err
		}
		idB, err := strconv.ParseInt(b.Id, 10, 64)
		if err != nil {
			return err
		}
		userIdA, err := strconv.ParseInt(a.User.Id, 10, 64)
		if err != nil {
			return err
		}
		userIdB, err := strconv.ParseInt(b.User.Id, 10, 64)
		if err != nil {
			return err
		}
		if userIdA == userIdB {
			return ErrMatchRejected
		}

		// Re-validate the tick's view of the world against current database
		// state while holding row locks.
		var liveCount int
		if err := tx.tx.Get(&liveCount,
			"SELECT count(*) FROM matchmake_requests WHERE id IN ($1, $2)", idA, idB); err != nil {
			return err
		}
		if liveCount != 2 {
			return ErrMatchRejected
		}

		rows, err := tx.tx.Query(
			"SELECT "+matchmakingRequestColumns+" FROM matchmake_requests WHERE id IN ($1, $2) ORDER BY id FOR UPDATE SKIP LOCKED",
			idA, idB)
		if err != nil {
			return err
		}
		live := make([]models.MatchmakingRequest, 0, 2)
		for rows.Next() {
			req, scanErr := scanMatchmakingRequest(rows)
			if scanErr != nil {
				rows.Close()
				return scanErr
			}
			live = append(live, req)
		}
		rows.Close()
		if len(live) != 2 {
			return ErrMatchRejected
		}

		now := time.Now().UTC()
		ts := pq.FormatTimestamp(now)

		created, err := tx.CreateGame(models.GameTypeStandard, 19, models.GameStateNegotiation,
			[]models.User{{NodeFields: models.NodeFields{Id: a.User.Id}}, {NodeFields: models.NodeFields{Id: b.User.Id}}})
		if err != nil {
			return err
		}

		gameId, err := strconv.ParseInt(created.Id, 10, 64)
		if err != nil {
			return err
		}

		// Claims are the hard guarantee. A unique-violation here means another
		// transaction already placed one of these users in a negotiating game.
		for _, userId := range []int64{userIdA, userIdB} {
			if _, err := tx.tx.Exec(
				"INSERT INTO matchmake_claims (user_id, game_id, created_at) VALUES ($1, $2, $3)",
				userId, gameId, ts); err != nil {
				if isUniqueViolation(err) {
					return ErrMatchRejected
				}
				return err
			}
		}

		if _, err := tx.tx.Exec("DELETE FROM matchmake_requests WHERE id IN ($1, $2)", idA, idB); err != nil {
			return err
		}

		// Durable per-user outcome: replays the notification on re-subscribe.
		for _, userId := range []int64{userIdA, userIdB} {
			if _, err := tx.tx.Exec(
				`INSERT INTO matchmake_outcomes (user_id, game_id, created_at) VALUES ($1, $2, $3)
				 ON CONFLICT (user_id) DO UPDATE SET game_id = EXCLUDED.game_id, created_at = EXCLUDED.created_at`,
				userId, gameId, ts); err != nil {
				return err
			}
		}

		payload := map[string]interface{}{"game": created.Id}
		if err := tx.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{Subject: a.User.Id, Event: "matched", Payload: payload}); err != nil {
			return err
		}
		if err := tx.Publish(pubsub.TopicCategoryMatchmakeRequests, pubsub.Event{Subject: b.User.Id, Event: "matched", Payload: payload}); err != nil {
			return err
		}

		game = created
		return nil
	})

	if err != nil {
		return nil, err
	}
	return game, nil
}

// PairMatchmakingBatch commits an entire matchmaking round inside a single
// transaction, which is what keeps a round over thousands of requests fast:
// regardless of pair count there is exactly one commit and therefore one
// durability round-trip instead of one per pair.
//
// Convergence is unchanged:
//   - every involved request is locked with SELECT ... FOR UPDATE SKIP LOCKED
//     (requests removed concurrently, or already taken by another round, are
//     simply missing),
//   - pairs referencing a missing request or a user already in a negotiating
//     game (matchmake_claims) are filtered out up front,
//   - the one-claim-per-user primary key remains a hard backstop — a
//     violation aborts and rolls the whole transaction back.
//
// Game creation, player edges, claims, request deletion, durable outcomes
// and pg_notify events all commit together or all roll back. The returned
// games are the games actually created for the surviving pairs.
func (r *Repository) PairMatchmakingBatch(pairs []models.MatchPair) ([]*models.Game, error) {
	if len(pairs) == 0 {
		return nil, nil
	}

	games := make([]*models.Game, 0, len(pairs))

	err := r.withTx(func(tx *Repository) error {
		// Normalize inputs once.
		reqIds := make([]int64, 0, len(pairs)*2)
		type parsedPair struct {
			reqA, reqB   int64
			userA, userB int64
			rawA, rawB   models.MatchmakingRequest
		}
		parsed := make([]parsedPair, 0, len(pairs))
		for _, p := range pairs {
			idA, err := strconv.ParseInt(p.A.Id, 10, 64)
			if err != nil {
				return err
			}
			idB, err := strconv.ParseInt(p.B.Id, 10, 64)
			if err != nil {
				return err
			}
			userA, err := strconv.ParseInt(p.A.User.Id, 10, 64)
			if err != nil {
				return err
			}
			userB, err := strconv.ParseInt(p.B.User.Id, 10, 64)
			if err != nil {
				return err
			}
			if userA == userB {
				return ErrMatchRejected
			}
			reqIds = append(reqIds, idA, idB)
			parsed = append(parsed, parsedPair{idA, idB, userA, userB, p.A, p.B})
		}

		// Lock and re-read the requests the round planned against. Rows that
		// vanished (cancellation, another round) are absent.
		rows, err := tx.tx.Query(
			"SELECT "+matchmakingRequestColumns+" FROM matchmake_requests WHERE id = ANY($1) ORDER BY id FOR UPDATE SKIP LOCKED",
			pq.Int64Array(reqIds))
		if err != nil {
			return err
		}
		liveReqIds := make(map[int64]models.MatchmakingRequest)
		for rows.Next() {
			req, scanErr := scanMatchmakingRequest(rows)
			if scanErr != nil {
				rows.Close()
				return scanErr
			}
			id, _ := strconv.ParseInt(req.Id, 10, 64)
			liveReqIds[id] = req
		}
		rows.Close()

		// Which users are already in a negotiating game? Such users cannot be
		// paired again; their pairs are dropped (not an error — normal racing
		// with an earlier committed round).
		allUsers := make([]int64, 0, len(parsed)*2)
		for _, p := range parsed {
			allUsers = append(allUsers, p.userA, p.userB)
		}
		claimRows, err := tx.tx.Query("SELECT user_id FROM matchmake_claims WHERE user_id = ANY($1)", pq.Int64Array(allUsers))
		if err != nil {
			return err
		}
		claimedUsers := make(map[int64]bool)
		for claimRows.Next() {
			var uid int64
			if err := claimRows.Scan(&uid); err != nil {
				claimRows.Close()
				return err
			}
			claimedUsers[uid] = true
		}
		claimRows.Close()

		// Keep only pairs whose both requests still exist and whose users are
		// not already in a negotiating game.
		kept := make([]parsedPair, 0, len(parsed))
		for _, p := range parsed {
			if _, ok := liveReqIds[p.reqA]; !ok {
				continue
			}
			if _, ok := liveReqIds[p.reqB]; !ok {
				continue
			}
			if claimedUsers[p.userA] || claimedUsers[p.userB] {
				continue
			}
			kept = append(kept, p)
		}
		if len(kept) == 0 {
			return nil
		}

		now := time.Now().UTC()
		ts := pq.FormatTimestamp(now)

		// One bulk insert for all games; ids come back in insertion order.
		gameRows, err := tx.tx.Query(
			`INSERT INTO games (type, state, board_size, created_at, updated_at)
			 SELECT 'STANDARD', 'NEGOTIATION', 19, $1, $1 FROM generate_series(1, $2)
			 RETURNING id`,
			ts, len(kept))
		if err != nil {
			return err
		}
		gameIds := make([]int64, 0, len(kept))
		for gameRows.Next() {
			var gid int64
			if err := gameRows.Scan(&gid); err != nil {
				gameRows.Close()
				return err
			}
			gameIds = append(gameIds, gid)
		}
		gameRows.Close()
		if len(gameIds) != len(kept) {
			return fmt.Errorf("expected %d games, created %d", len(kept), len(gameIds))
		}

		// Player edges, claims, outcomes: unnest parallel arrays so each kept
		// pair maps to its game id positionally.
		edgeGameIds := make([]int64, 0, len(kept)*2)
		edgeUserIds := make([]int64, 0, len(kept)*2)
		claimGameIds := make([]int64, 0, len(kept)*2)
		claimUserIds := make([]int64, 0, len(kept)*2)
		keptReqIds := make([]int64, 0, len(kept)*2)
		notifySubjects := make([]string, 0, len(kept)*2)
		notifyGames := make([]string, 0, len(kept)*2)
		for idx, p := range kept {
			gid := gameIds[idx]
			edgeGameIds = append(edgeGameIds, gid, gid)
			edgeUserIds = append(edgeUserIds, p.userA, p.userB)
			claimGameIds = append(claimGameIds, gid, gid)
			claimUserIds = append(claimUserIds, p.userA, p.userB)
			keptReqIds = append(keptReqIds, p.reqA, p.reqB)
			gameIdStr := strconv.FormatInt(gid, 10)
			notifyGames = append(notifyGames, gameIdStr, gameIdStr)
			notifySubjects = append(notifySubjects, p.rawA.User.Id, p.rawB.User.Id)
		}

		if _, err := tx.tx.Exec(
			`INSERT INTO game_user (game_id, user_id, type, created_at, updated_at)
			 SELECT g, u, 'PLAYER', $1, $1 FROM unnest($2::int[], $3::int[]) AS t(g, u)`,
			ts, pq.Int64Array(edgeGameIds), pq.Int64Array(edgeUserIds)); err != nil {
			return err
		}

		// Hard backstop: with pre-filtering no conflict is expected; a
		// conflict still aborts the whole transaction rather than silently
		// placing a user in two negotiating games.
		result, err := tx.tx.Exec(
			`INSERT INTO matchmake_claims (user_id, game_id, created_at)
			 SELECT u, g, $1 FROM unnest($2::int[], $3::int[]) AS t(g, u)`,
			ts, pq.Int64Array(claimGameIds), pq.Int64Array(claimUserIds))
		if err != nil {
			if isUniqueViolation(err) {
				return ErrMatchRejected
			}
			return err
		}
		if rowsAffected, _ := result.RowsAffected(); int(rowsAffected) != len(claimUserIds) {
			return ErrMatchRejected
		}

		if _, err := tx.tx.Exec("DELETE FROM matchmake_requests WHERE id = ANY($1)", pq.Int64Array(keptReqIds)); err != nil {
			return err
		}

		if _, err := tx.tx.Exec(
			`INSERT INTO matchmake_outcomes (user_id, game_id, created_at)
			 SELECT u, g, $1 FROM unnest($2::int[], $3::int[]) AS t(g, u)
			 ON CONFLICT (user_id) DO UPDATE SET game_id = EXCLUDED.game_id, created_at = EXCLUDED.created_at`,
			ts, pq.Int64Array(claimGameIds), pq.Int64Array(claimUserIds)); err != nil {
			return err
		}

		// All notifications in one statement; pg_notify only fires on commit.
		if _, err := tx.tx.Exec(
			`SELECT pg_notify($1, json_build_object('subject', s, 'event', 'matched', 'payload', json_build_object('game', g))::text)
			 FROM unnest($2::text[], $3::text[]) AS t(s, g)`,
			string(pubsub.TopicCategoryMatchmakeRequests), pq.StringArray(notifySubjects), pq.StringArray(notifyGames)); err != nil {
			return err
		}

		// Build return values directly: reading via GetGameById would go
		// through the non-transactional pool and could not see these rows
		// before commit. The column values are fully known up front.
		for _, gid := range gameIds {
			games = append(games, &models.Game{
				NodeFields: models.NodeFields{Id: strconv.FormatInt(gid, 10), CreatedAt: now, UpdatedAt: now},
				Type:       models.GameTypeStandard,
				State:      models.GameStateNegotiation,
				BoardSize:  19,
			})
		}
		return nil
	})

	if err != nil {
		return nil, err
	}
	return games, nil
}

// GetLatestMatchmakeOutcome returns the user's most recent pairing result,
// or (nil, nil) when the user has never been paired. This is the recovery
// path that makes a missed "matched" notification survivable: a
// re-subscribing client is handed this row first.
func (r *Repository) GetLatestMatchmakeOutcome(userId string) (*models.MatchmakeOutcome, error) {
	id, err := strconv.ParseInt(userId, 10, 64)
	if err != nil {
		return nil, err
	}

	var outcomeId int64
	var gameId int64
	var createdAt time.Time
	err = r.queryer().QueryRowx(
		"SELECT id, user_id, game_id, created_at FROM matchmake_outcomes WHERE user_id = $1", id).
		Scan(&outcomeId, &id, &gameId, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	game, err := r.GetGameById(strconv.FormatInt(gameId, 10))
	if err != nil {
		return nil, err
	}

	return &models.MatchmakeOutcome{
		NodeFields: models.NodeFields{Id: strconv.FormatInt(outcomeId, 10), CreatedAt: createdAt},
		User:       models.User{NodeFields: models.NodeFields{Id: strconv.FormatInt(id, 10)}},
		Game:       *game,
	}, nil
}

// ReconcileMatchmakeClaims deletes claims whose game has left the
// NEGOTIATION state, plus any claim referencing a game that no longer exists.
// It runs at matchmaker startup and each tick so that, after a crash,
// bookkeeping converges to reality and users are not trapped out of future
// matchmaking. Claims for live negotiating games are always retained — that
// is what prevents a second game from being created after restart.
func (r *Repository) ReconcileMatchmakeClaims() error {
	_, err := r.execer().Exec(
		`DELETE FROM matchmake_claims c
		 WHERE NOT EXISTS (
		     SELECT 1 FROM games g
		     WHERE g.id = c.game_id AND g.state = 'NEGOTIATION'
		 )`)
	return err
}

func (r *Repository) queryer() sqlx.Queryer {
	if r.tx != nil {
		return r.tx
	}
	return r.db
}

func (r *Repository) execer() sqlx.Execer {
	if r.tx != nil {
		return r.tx
	}
	return r.db
}
