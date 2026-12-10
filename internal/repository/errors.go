package repository

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"
)

// postgresUniqueViolation is the SQLSTATE code PostgreSQL returns for unique
// constraint and unique index violations.
const postgresUniqueViolation = "23505"

// isDuplicateKeyError reports whether err is a PostgreSQL unique violation,
// regardless of whether GORM surfaced it through pgconn or a wrapped driver
// error.
func isDuplicateKeyError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == postgresUniqueViolation
	}
	return false
}
