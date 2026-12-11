package mariadb

import (
	"context"
	"database/sql"
	"errors"

	"github.com/roledio/roled/auth/internal/entities"
	"github.com/roledio/roled/auth/internal/repositories/interfaces"
	"github.com/roledio/roled/auth/pkg/repositories"
)

type authCodeRepository struct {
	qx repositories.QueryExecutor
}

func NewAuthCodeRepository(qx repositories.QueryExecutor) interfaces.AuthCodeRepository {
	return &authCodeRepository{qx: qx}
}

func (r *authCodeRepository) Create(ctx context.Context, authCode *entities.AuthCode) error {
	var q = `INSERT INTO auth_codes (
				id,
				account_id,
				project_id,
				client_id,
				user_id,
				code_hash,
				code_challenge,
				code_challenge_method,
				redirect_uri,
				state,
				expires_at,
				used_at
			) VALUES (
				:id,
				:account_id,
				:project_id,
				:client_id,
				:user_id,
				:code_hash,
				:code_challenge,
				:code_challenge_method,
				:redirect_uri,
				:state,
				:expires_at,
				:used_at
			)`
	_, err := r.qx.NamedExecContext(ctx, q, authCode)
	return err
}

func (r *authCodeRepository) FindByClientIDAndCodeHash(ctx context.Context, clientID string, codeHash string) (*entities.AuthCode, error) {
	var q = "SELECT * FROM auth_codes WHERE client_id = ? AND code_hash = ? LIMIT 1"
	var authCode entities.AuthCode
	err := r.qx.GetContext(ctx, &authCode, q, clientID, codeHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &authCode, err
}

// UpdateUsedAuthCode atomically consumes an authorization code.
//
// The UPDATE is guarded with `used_at IS NULL`, so it only ever transitions an
// unused code to a used one. Under concurrent exchanges of the same code the
// first transaction to acquire the row lock updates exactly one row and
// commits; every other transaction re-evaluates the guard against the latest
// committed row and reports zero affected rows. This makes the DB the single
// source of truth for the "consume exactly once" invariant, independent of the
// cache layer.
//
// A zero return value therefore means the code was already consumed (or is
// otherwise no longer consumable) and the caller must reject the exchange.
//
// The `expires_at > UTC_TIMESTAMP(4)` predicate is evaluated atomically with the
// used marker so a code that expires between the caller's read and this UPDATE
// is still rejected. UTC is used deliberately: expires_at is written by the Go
// MySQL driver, which serialises time.Time in UTC (the connection does not set a
// `loc`, so the driver defaults to UTC). Comparing against server-local NOW()
// would misjudge expiry whenever the database's session time zone is not UTC.
func (r *authCodeRepository) UpdateUsedAuthCode(ctx context.Context, authCode *entities.AuthCode) (int, error) {
	var q = `UPDATE auth_codes SET used_at = NOW(4), updated_at = NOW(4) WHERE id = ? AND used_at IS NULL AND expires_at > UTC_TIMESTAMP(4)`
	return repositories.ExecOne(ctx, r.qx, q, authCode.ID)
}
