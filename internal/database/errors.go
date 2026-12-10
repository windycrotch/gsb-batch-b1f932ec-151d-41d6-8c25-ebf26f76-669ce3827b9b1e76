package database

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	apperror "github.com/sandesh-engineering/gatekeeper.git/internal/shared/apperror"
)

/* Postgres error codes: https://www.postgresql.org/docs/current/errcodes-appendix.html */
const (
	pgUniqueViolation     = "23505"
	pgForeignKeyViolation = "23503"
)

// MapError turns known database errors into an *apperror.AppError with a
// client-safe message. Any other error is returned unchanged.
//
// Use it in repositories: return database.MapError(err)
func MapError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return apperror.New(http.StatusNotFound, apperror.CodeNotFound, "Resource not found", err, true)
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case pgUniqueViolation:
			return apperror.New(http.StatusConflict, apperror.CodeConflict, "Resource already exists", err, true)
		case pgForeignKeyViolation:
			return apperror.New(http.StatusConflict, apperror.CodeConflict, "Referenced resource does not exist", err, true)
		}
	}

	return err
}
