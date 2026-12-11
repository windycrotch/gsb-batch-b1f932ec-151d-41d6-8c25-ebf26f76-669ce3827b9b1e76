package mariadb

import (
	"context"
	"database/sql"
	"errors"

	"github.com/roledio/roled/auth/internal/constants"
	"github.com/roledio/roled/auth/internal/entities"
	"github.com/roledio/roled/auth/internal/repositories/interfaces"
	"github.com/roledio/roled/auth/pkg/repositories"
)

type refreshTokenRepository struct {
	qx repositories.QueryExecutor
}

func NewRefreshTokenRepository(qx repositories.QueryExecutor) interfaces.RefreshTokenRepository {
	return &refreshTokenRepository{qx: qx}
}

func (r *refreshTokenRepository) FindByClientIDAndRefreshTokenHash(ctx context.Context, clientID, refreshTokenHash string) (*entities.RefreshToken, error) {
	var q = "SELECT * FROM refresh_tokens WHERE client_id = ? AND refresh_token_hash = ? LIMIT 1"
	var refreshToken entities.RefreshToken
	err := r.qx.GetContext(ctx, &refreshToken, q, clientID, refreshTokenHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &refreshToken, err
}

// UpdateUsedRefreshToken atomically consumes a refresh token.
//
// The UPDATE is guarded with `status = 'issued' AND used_at IS NULL`, so a token
// can only transition from issued+unused to used exactly once. Under concurrent
// refreshes of the same token the first transaction to acquire the row lock
// updates exactly one row; every other transaction re-evaluates the guard
// against the latest committed row and reports zero affected rows. This keeps
// the DB as the single source of truth for the "consume exactly once"
// invariant, independent of the cache layer. Because the guard also pins
// `status = 'issued'`, a token revoked by a concurrent request can never be
// consumed even if a stale cache entry still reports it as issued.
//
// The expiry predicate (`issued_at + expires_in > UTC_TIMESTAMP(4)`) is
// evaluated atomically with the used marker, so a token that expires between the
// caller's read and this UPDATE is still rejected. UTC is used deliberately:
// issued_at is written by the Go MySQL driver, which serialises time.Time in UTC
// (the connection does not set a `loc`, so the driver defaults to UTC).
// Comparing against server-local NOW() would misjudge expiry whenever the
// database's session time zone is not UTC. Expired, revoked, and already-used
// tokens therefore never succeed regardless of how concurrent requests
// interleave.
//
// A zero return value therefore means the token is no longer consumable (already
// used, revoked, expired, or otherwise not issued) and the caller must reject
// the exchange.
func (r *refreshTokenRepository) UpdateUsedRefreshToken(ctx context.Context, refreshToken *entities.RefreshToken) (int, error) {
	var q = `UPDATE refresh_tokens SET status = ?, used_at = NOW(4), updated_at = NOW(4)
			 WHERE id = ? AND status = ? AND used_at IS NULL
			   AND issued_at IS NOT NULL AND expires_in IS NOT NULL
			   AND DATE_ADD(issued_at, INTERVAL expires_in SECOND) > UTC_TIMESTAMP(4)`
	return repositories.ExecOne(ctx, r.qx, q, constants.RefreshTokenStatusUsed, refreshToken.ID, constants.RefreshTokenStatusIssued)
}

func (r *refreshTokenRepository) UpdateAsRevoked(ctx context.Context, refreshToken *entities.RefreshToken) (int, error) {
	var q = "UPDATE refresh_tokens SET status = ?, revoked_at = NOW(4), updated_at = NOW(4) WHERE id = ?"
	return repositories.ExecOne(ctx, r.qx, q, constants.RefreshTokenStatusRevoked, refreshToken.ID)
}

func (r *refreshTokenRepository) Create(ctx context.Context, refreshToken *entities.RefreshToken) error {
	var q = `INSERT INTO refresh_tokens (
				id, 
				account_id, 
				project_id, 
				client_id, 
				user_id,
				refresh_token_hash, 
				status, 
				expires_in, 
				issued_at
			) VALUES (
				:id,
				:account_id,
				:project_id,
				:client_id,
				:user_id,
				:refresh_token_hash,
				:status,
				:expires_in,
				:issued_at
			)`
	_, err := r.qx.NamedExecContext(ctx, q, refreshToken)
	return err
}
