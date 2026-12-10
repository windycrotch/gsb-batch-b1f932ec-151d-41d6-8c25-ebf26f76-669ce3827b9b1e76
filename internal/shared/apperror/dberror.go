package apperror

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

func IsPolicyNameConflict(err error) bool {
	var pgErr *pgconn.PgError

	return errors.As(err, &pgErr) &&
		pgErr.Code == "23505" &&
		pgErr.ConstraintName == "idx_policy_name"
}
