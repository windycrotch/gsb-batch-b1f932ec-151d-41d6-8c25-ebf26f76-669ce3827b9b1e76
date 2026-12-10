package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"keyway/internal/connection"
	"keyway/internal/flow"
)

// authRequestColumns lists one pending-login row in table order, shared by
// the row scanners below so the column list can never drift between reads.
const authRequestColumns = `id, tenant_id, connection_id, connection_epoch, protocol, state,
	app_state, nonce, saml_request_id, redirect_uri, expires_at, created_at`

// scanAuthRequest maps one auth_requests row (selected as
// authRequestColumns) onto the flow record.
func scanAuthRequest(row interface{ Scan(dest ...any) error }) (flow.AuthRequest, error) {
	var r flow.AuthRequest
	var protocol string
	var expires, created int64
	err := row.Scan(&r.ID, &r.TenantID, &r.ConnectionID, &r.ConnectionEpoch, &protocol, &r.State,
		&r.AppState, &r.Nonce, &r.SAMLRequestID, &r.RedirectURI, &expires, &created)
	if err != nil {
		return flow.AuthRequest{}, err
	}
	r.Protocol = connection.ConnectionType(protocol)
	r.ExpiresAt = time.Unix(expires, 0).UTC()
	r.CreatedAt = time.Unix(created, 0).UTC()
	return r, nil
}

// SaveAuthRequest records one pending login started by /authorize.
func (s *SQLiteStore) SaveAuthRequest(ctx context.Context, r flow.AuthRequest) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO auth_requests(`+authRequestColumns+`)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.TenantID, r.ConnectionID, r.ConnectionEpoch, string(r.Protocol), r.State,
		r.AppState, r.Nonce, r.SAMLRequestID, r.RedirectURI,
		r.ExpiresAt.Unix(), r.CreatedAt.Unix())
	if err != nil {
		return fmt.Errorf("storage: save auth request %q: %w", r.ID, err)
	}
	return nil
}

// GetAuthRequest fetches one pending login by ID.
func (s *SQLiteStore) GetAuthRequest(ctx context.Context, id string) (flow.AuthRequest, error) {
	r, err := scanAuthRequest(s.db.QueryRowContext(ctx,
		`SELECT `+authRequestColumns+` FROM auth_requests WHERE id = ?`, id))
	if err == sql.ErrNoRows {
		return flow.AuthRequest{}, flow.ErrNotFound
	}
	if err != nil {
		return flow.AuthRequest{}, fmt.Errorf("storage: get auth request %q: %w", id, err)
	}
	return r, nil
}

// ClaimAuthRequest atomically wins one pending login for its callback: a
// single DELETE with a RETURNING clause, gated on state, protocol,
// connection, and the expiry window. Exactly one of any number of
// concurrent callbacks receives the record; duplicates, retries, expired
// logins, and cross-protocol or cross-connection states all report
// ErrNotFound identically, so one login can never mint two codes and the
// outcome of a repeated callback never varies.
func (s *SQLiteStore) ClaimAuthRequest(ctx context.Context, state string, protocol connection.ConnectionType, connectionID string, nowUnix int64) (flow.AuthRequest, error) {
	r, err := scanAuthRequest(s.db.QueryRowContext(ctx,
		`DELETE FROM auth_requests
		 WHERE state = ? AND protocol = ? AND connection_id = ? AND expires_at > ?
		 RETURNING `+authRequestColumns,
		state, string(protocol), connectionID, nowUnix))
	if err == sql.ErrNoRows {
		return flow.AuthRequest{}, flow.ErrNotFound
	}
	if err != nil {
		return flow.AuthRequest{}, fmt.Errorf("storage: claim auth request: %w", err)
	}
	return r, nil
}

// DeleteAuthRequest discards one pending login.
func (s *SQLiteStore) DeleteAuthRequest(ctx context.Context, id string) error {
	result, err := s.db.ExecContext(ctx, `DELETE FROM auth_requests WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("storage: delete auth request %q: %w", id, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: delete auth request %q: %w", id, err)
	}
	if affected == 0 {
		return flow.ErrNotFound
	}
	return nil
}

// DeleteExpired removes pending logins and codes past their expiry,
// reporting how many records were removed.
func (s *SQLiteStore) DeleteExpired(ctx context.Context, nowUnix int64) (int64, error) {
	requests, err := s.db.ExecContext(ctx, `DELETE FROM auth_requests WHERE expires_at <= ?`, nowUnix)
	if err != nil {
		return 0, fmt.Errorf("storage: delete expired: %w", err)
	}
	codes, err := s.db.ExecContext(ctx, `DELETE FROM auth_codes WHERE expires_at <= ?`, nowUnix)
	if err != nil {
		return 0, fmt.Errorf("storage: delete expired: %w", err)
	}
	removedRequests, err := requests.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("storage: delete expired: %w", err)
	}
	removedCodes, err := codes.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("storage: delete expired: %w", err)
	}
	return removedRequests + removedCodes, nil
}
