package wallet

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	walletdto "twitter_clone/internal/modules/wallet/dto"
	"twitter_clone/internal/pkg/apperror"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// DedupWindow is how long an identical natural transfer
// (same sender, receiver, amount and currency) is treated as a retry of the
// same logical operation. Repeats inside the window collapse to the first
// committed transfer; after the window the same tuple may transfer again.
const defaultDedupWindow = 60 * time.Second

// transferTxTimeout bounds a single transfer transaction so a stalled database
// cannot hold the HTTP request (and the pool connection) indefinitely.
const defaultTransferTxTimeout = 10 * time.Second

// transferTxTimeoutFromEnv allows tuning the per-attempt transaction budget
// via WALLET_TX_TIMEOUT_SECONDS (mainly useful on heavily loaded test hosts).
func transferTxTimeoutFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WALLET_TX_TIMEOUT_SECONDS"))
	if raw == "" {
		return defaultTransferTxTimeout
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs <= 0 {
		return defaultTransferTxTimeout
	}
	return time.Duration(secs) * time.Second
}

// maxPageSize caps ledger page sizes coming from the API.
const maxPageSize = 100

// TransferCommand is the validated, transport-independent description of a
// transfer request. IdempotencyKey is optional: when empty the repository
// fingerprints the natural tuple (from/to/amount/currency) for short-window
// dedup; when supplied (e.g. an Idempotency-Key header) it is used verbatim
// as the idempotency identity.
type TransferCommand struct {
	FromUserID     int64
	ToUserID       int64
	Amount         int64
	CurrencyCode   string
	IdempotencyKey string
}

// TransferResult reports the outcome of a transfer attempt.
type TransferResult struct {
	// TransferID is the primary key of the transfers row that represents the
	// logical transfer (also shared by the two paired ledger entries).
	TransferID int64
	// Duplicated is true when the request was a replay of an already committed
	// transfer; no new balances or ledger rows were written.
	Duplicated bool
}

// LedgerPage is a stable, keyset-paginated slice of ledger entries.
type LedgerPage struct {
	Entries    []walletdto.LedgerModel
	Total      int64
	NextCursor string
}

// TransferTxRepository is the atomic transfer capability implemented by
// *WalletRepository. The Service depends on the legacy Repository interface
// and optionally asserts this capability so existing constructors and mocks
// keep compiling.
type TransferTxRepository interface {
	TransferTx(ctx context.Context, cmd TransferCommand) (*TransferResult, *apperror.AppError)
}

// LedgerPageRepository is the stable cursor pagination capability.
type LedgerPageRepository interface {
	GetLedgerPage(ctx context.Context, userID int64, limit int, cursor string) (*LedgerPage, *apperror.AppError)
}

// EnsureSchema creates the wallet schema (and any columns/indexes introduced by
// the atomic-transfer fix) if it is missing. It is idempotent and safe to run
// on every startup; the canonical DDL also lives in
// migrations/000002_wallet_transfer.up.sql and schema.sql.
func (r *WalletRepository) EnsureSchema(ctx context.Context) *apperror.AppError {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS public.currencies (
			code VARCHAR(16) PRIMARY KEY,
			name VARCHAR(64) NOT NULL DEFAULT '',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`,
		`INSERT INTO public.currencies (code, name) VALUES ('COIN', 'Coin')
		 ON CONFLICT (code) DO NOTHING`,
		`CREATE TABLE IF NOT EXISTS public.wallets (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL,
			currency_code VARCHAR(16) NOT NULL REFERENCES public.currencies (code),
			balance BIGINT NOT NULL DEFAULT 0 CHECK (balance >= 0),
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			CONSTRAINT wallets_user_currency_key UNIQUE (user_id, currency_code)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_wallets_currency_code ON public.wallets (currency_code)`,
		`CREATE TABLE IF NOT EXISTS public.ledger_entries (
			id BIGSERIAL PRIMARY KEY,
			user_id BIGINT NOT NULL,
			related_user_id BIGINT,
			currency_code VARCHAR(16) NOT NULL REFERENCES public.currencies (code),
			entry_type VARCHAR(32) NOT NULL,
			amount BIGINT NOT NULL,
			type VARCHAR(32) NOT NULL DEFAULT 'transfer',
			transfer_id BIGINT,
			idem_key VARCHAR(128),
			meta JSONB NOT NULL DEFAULT '{}'::jsonb,
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			CONSTRAINT ledger_entries_amount_nonzero CHECK (amount <> 0)
		)`,
		`ALTER TABLE public.ledger_entries ADD COLUMN IF NOT EXISTS transfer_id BIGINT`,
		`ALTER TABLE public.ledger_entries ADD COLUMN IF NOT EXISTS idem_key VARCHAR(128)`,
		`CREATE INDEX IF NOT EXISTS idx_ledger_entries_user_time
			ON public.ledger_entries (user_id, created_at DESC, id DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_ledger_entries_transfer
			ON public.ledger_entries (transfer_id) WHERE transfer_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_entries_transfer_side
			ON public.ledger_entries (transfer_id, user_id) WHERE transfer_id IS NOT NULL`,
		`CREATE TABLE IF NOT EXISTS public.transfers (
			id BIGSERIAL PRIMARY KEY,
			idem_key VARCHAR(128) NOT NULL,
			from_user_id BIGINT NOT NULL,
			to_user_id BIGINT NOT NULL,
			currency_code VARCHAR(16) NOT NULL REFERENCES public.currencies (code),
			amount BIGINT NOT NULL CHECK (amount > 0),
			status VARCHAR(16) NOT NULL DEFAULT 'committed',
			created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			CONSTRAINT transfers_no_self CHECK (from_user_id <> to_user_id)
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS uq_transfers_idem_key ON public.transfers (idem_key)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_from_user ON public.transfers (from_user_id, created_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_transfers_to_user ON public.transfers (to_user_id, created_at DESC)`,
	}

	for _, stmt := range stmts {
		if _, err := r.db.Exec(ctx, stmt); err != nil {
			return apperror.DB("failed to ensure wallet schema", err)
		}
	}
	return nil
}

// DedupWindowFromEnv resolves the short-window dedup duration.
func DedupWindowFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv("WALLET_IDEMPOTENCY_WINDOW_SECONDS"))
	if raw == "" {
		return defaultDedupWindow
	}
	secs, err := strconv.Atoi(raw)
	if err != nil || secs < 0 {
		return defaultDedupWindow
	}
	return time.Duration(secs) * time.Second
}

// NaturalIdempotencyKey fingerprints the exact natural identity of a
// transfer. Currency is normalized (upper-cased/trimmed) so "coin" and "COIN"
// refer to the same fingerprint; the currency check itself is exact against
// the currencies table.
func NaturalIdempotencyKey(fromUserID, toUserID int64, amount int64, currencyCode string) string {
	raw := fmt.Sprintf("natural-transfer|%d|%d|%d|%s",
		fromUserID, toUserID, amount, strings.ToUpper(strings.TrimSpace(currencyCode)))
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func clientIdempotencyKey(clientKey string) string {
	sum := sha256.Sum256([]byte("client-idempotency-key|" + strings.TrimSpace(clientKey)))
	return hex.EncodeToString(sum[:])
}

// TransferTx executes a transfer as a single ACID transaction:
//
//	currency validation -> idempotency claim -> sender row lock + balance
//	check -> debit sender -> credit receiver -> paired ledger rows -> commit
//
// Every step participates in the same transaction, so any failure rolls back
// the balance changes, the transfer record and BOTH ledger entries together.
// Concurrent identical requests are serialized by the unique idem_key index;
// the loser observes the committed transfer and reports Duplicated instead of
// writing a second pair. Deadlocks/serialization errors are retried with the
// same idempotency key (a retried attempt either runs once more or observes
// the commit of an earlier attempt).
func (r *WalletRepository) TransferTx(ctx context.Context, cmd TransferCommand) (*TransferResult, *apperror.AppError) {
	r.ensureSchemaOnce()
	idemKey := NaturalIdempotencyKey(cmd.FromUserID, cmd.ToUserID, cmd.Amount, cmd.CurrencyCode)
	if strings.TrimSpace(cmd.IdempotencyKey) != "" {
		idemKey = clientIdempotencyKey(cmd.IdempotencyKey)
	}
	window := DedupWindowFromEnv()

	var lastErr *apperror.AppError
	// A handful of attempts is plenty: contention on one hot sender row resolves
	// on the first retry; deadlocks between opposite directions are rare.
	for attempt := 0; attempt < 4; attempt++ {
		res, appErr := r.transferOnce(ctx, cmd, idemKey, window)
		if appErr == nil {
			return res, nil
		}
		lastErr = appErr
		if !isRetryableTransferError(appErr) {
			return nil, appErr
		}
		backoff := time.Duration(attempt+1) * 5 * time.Millisecond
		select {
		case <-ctx.Done():
			return nil, apperror.DB("transfer canceled while retrying", ctx.Err())
		case <-time.After(backoff):
		}
	}
	return nil, lastErr
}

func (r *WalletRepository) transferOnce(
	ctx context.Context,
	cmd TransferCommand,
	idemKey string,
	window time.Duration,
) (*TransferResult, *apperror.AppError) {
	ctx, cancel := context.WithTimeout(ctx, transferTxTimeoutFromEnv())
	defer cancel()

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, apperror.DB("failed to begin transfer transaction", err)
	}

	committed := false
	rollback := func() {
		if committed {
			return
		}
		// Use an independent short context so a timeout/canceled request ctx
		// cannot prevent the rollback from reaching the server.
		rbCtx, rbCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer rbCancel()
		_ = tx.Rollback(rbCtx)
	}
	defer rollback()

	// 1. Currency must exist before anything is written.
	var currencyExists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM public.currencies WHERE code = $1)`,
		cmd.CurrencyCode,
	).Scan(&currencyExists); err != nil {
		return nil, apperror.DB("failed to verify currency", err)
	}
	if !currencyExists {
		return nil, apperror.Validation("invalid currency code: "+cmd.CurrencyCode, nil, nil)
	}

	// 2. Forget fingerprint rows older than the dedup window so the same natural
	//    tuple can be transferred again later. Expired rows are deleted inside
	//    the transaction; the unique index still guards all live duplicates.
	if _, err := tx.Exec(ctx,
		`DELETE FROM public.transfers
		  WHERE idem_key = $1
		    AND created_at < now() - make_interval(secs => $2::double precision)`,
		idemKey, window.Seconds(),
	); err != nil {
		return nil, apperror.DB("failed to expire idempotency record", err)
	}

	// 3. Claim the idempotency identity. ON CONFLICT DO NOTHING + RETURNING
	//    yields no row when a live duplicate already owns the key.
	var transferID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO public.transfers
			(idem_key, from_user_id, to_user_id, currency_code, amount, status)
		VALUES ($1, $2, $3, $4, $5, 'committed')
		ON CONFLICT (idem_key) DO NOTHING
		RETURNING id`,
		idemKey, cmd.FromUserID, cmd.ToUserID, cmd.CurrencyCode, cmd.Amount,
	).Scan(&transferID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return r.resolveDuplicate(ctx, tx, idemKey)
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return r.resolveDuplicate(ctx, tx, idemKey)
		}
		return nil, apperror.DB("failed to create transfer record", err)
	}

	// 4. Credit the receiver first, creating the wallet if this is its first
	//    entry. This only touches the receiver row, so it does not extend the
	//    critical section on the hot sender row.
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.wallets (user_id, currency_code, balance)
		VALUES ($1, $2, $3)
		ON CONFLICT (user_id, currency_code)
		DO UPDATE SET balance = public.wallets.balance + EXCLUDED.balance,
		              updated_at = now()`,
		cmd.ToUserID, cmd.CurrencyCode, cmd.Amount,
	); err != nil {
		return nil, apperror.DB("failed to credit receiver wallet", err)
	}

	senderRef := cmd.ToUserID
	receiverRef := cmd.FromUserID
	meta := map[string]any{"transfer_id": transferID}

	// 5. Write BOTH paired ledger legs in one statement: the sender leg is a
	//    signed negative 'gift_out', the receiver leg a signed positive
	//    'gift_in'; they share transfer_id and idem_key. The partial unique
	//    index (transfer_id, user_id) guarantees exactly one row per side.
	if _, err := tx.Exec(ctx, `
		INSERT INTO public.ledger_entries
			(user_id, related_user_id, currency_code, entry_type, amount, type,
			 transfer_id, idem_key, meta)
		SELECT v.user_id, v.related_user_id, $3, v.entry_type, v.amount, 'transfer',
		       $5, $6, $7::jsonb
		FROM (VALUES
			($1::bigint, $2::bigint, 'gift_out', -$4::bigint),
			($8::bigint, $9::bigint, 'gift_in',  $4::bigint)
		) AS v(user_id, related_user_id, entry_type, amount)`,
		cmd.FromUserID, &senderRef, cmd.CurrencyCode, cmd.Amount,
		transferID, idemKey, meta,
		cmd.ToUserID, &receiverRef,
	); err != nil {
		return nil, apperror.DB("failed to insert paired ledger entries", err)
	}

	// 6. Debit the sender LAST, inside a single conditional UPDATE ...
	//    RETURNING that acquires the sender row lock, checks the locked
	//    current balance and debits atomically. Keeping this as the final write
	//    minimizes how long the hot sender row lock is held (only this update
	//    plus commit), so a 50-way burst on one sender queues for the shortest
	//    possible time. The WHERE clause and the balance >= 0 CHECK make an
	//    overdraft impossible; zero rows means missing/insufficient wallet and
	//    the whole transaction (receiver credit, ledger pair, idempotency row)
	//    is rolled back.
	var senderNewBalance int64
	err = tx.QueryRow(ctx, `
		UPDATE public.wallets
		SET balance = balance - $3,
		    updated_at = now()
		WHERE user_id = $1
		  AND currency_code = $2
		  AND balance >= $3
		RETURNING balance`,
		cmd.FromUserID, cmd.CurrencyCode, cmd.Amount,
	).Scan(&senderNewBalance)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, apperror.Validation("insufficient balance", nil, nil)
		}
		return nil, apperror.DB("failed to debit sender wallet", err)
	}
	_ = senderNewBalance

	// 7. Commit atomically. A failure here (connection drop, commit error)
	//    leaves the database with either the whole transfer or nothing.
	if err := tx.Commit(ctx); err != nil {
		return nil, apperror.DB("failed to commit transfer", err)
	}
	committed = true
	return &TransferResult{TransferID: transferID, Duplicated: false}, nil
}

// resolveDuplicate handles a lost idempotency race: the key already belongs to
// a live (committed or in-flight) transfer. It waits on the row lock via the
// SELECT and returns the original transfer id. The calling transaction is
// read-only and is committed to release resources.
func (r *WalletRepository) resolveDuplicate(
	ctx context.Context,
	tx pgx.Tx,
	idemKey string,
) (*TransferResult, *apperror.AppError) {
	var existingID int64
	if err := tx.QueryRow(ctx,
		`SELECT id FROM public.transfers WHERE idem_key = $1`,
		idemKey,
	).Scan(&existingID); err != nil {
		return nil, apperror.DB("failed to load idempotent transfer", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, apperror.DB("failed to commit duplicate lookup", err)
	}
	return &TransferResult{TransferID: existingID, Duplicated: true}, nil
}

// isRetryableTransferError reports whether a failed attempt is safe to retry
// with the same idempotency key: deadlocks and serialization anomalies are
// resolved by re-running; connection-level failures may have aborted the
// transaction and the idempotency key makes a retry safe even if the commit
// outcome was ambiguous.
func isRetryableTransferError(appErr *apperror.AppError) bool {
	if appErr == nil || appErr.Err == nil {
		return false
	}
	// The per-attempt budget expired while queued on a hot row lock or while
	// the host was saturated; a fresh attempt gets a new budget and the
	// idempotency key makes a retried commit safe.
	if errors.Is(appErr.Err, context.DeadlineExceeded) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(appErr.Err, &pgErr) {
		switch pgErr.Code {
		case "40P01", // deadlock_detected
			"40001", // serialization_failure
			"57014", // query_canceled (e.g. lock-wait budget exceeded under contention)
			"08006", // connection_failure
			"08003", // connection_does_not_exist
			"57P01", // admin_shutdown
			"57P02", // crash_shutdown
			"57P03": // cannot_connect_now
			return true
		}
		return false
	}
	var connectErr *pgconn.ConnectError
	if errors.As(appErr.Err, &connectErr) {
		return true
	}
	return false
}

// EncodeCursor encodes the stable keyset position (created_at microseconds,
// id) into an opaque URL-safe cursor.
func EncodeCursor(createdAt time.Time, id int64) string {
	raw := fmt.Sprintf("%d|%d", createdAt.UTC().UnixMicro(), id)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func DecodeCursor(cursor string) (time.Time, int64, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(cursor))
	if err != nil {
		// Also accept standard base64 with padding.
		raw, err = base64.StdEncoding.DecodeString(strings.TrimSpace(cursor))
		if err != nil {
			return time.Time{}, 0, errors.New("invalid ledger cursor")
		}
	}
	parts := strings.Split(string(raw), "|")
	if len(parts) != 2 {
		return time.Time{}, 0, errors.New("invalid ledger cursor")
	}
	micros, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("invalid ledger cursor time: %w", err)
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("invalid ledger cursor id: %w", err)
	}
	return time.UnixMicro(micros).UTC(), id, nil
}

// GetLedgerPage returns a stable reverse-chronological page using keyset
// pagination on (created_at DESC, id DESC). Unlike LIMIT/OFFSET over a moving
// result set, paging with the returned cursor never repeats or skips entries
// when new transfers are appended while the user pages through history.
func (r *WalletRepository) GetLedgerPage(
	ctx context.Context,
	userID int64,
	limit int,
	cursor string,
) (*LedgerPage, *apperror.AppError) {
	r.ensureSchemaOnce()
	if limit <= 0 {
		limit = 20
	}
	if limit > maxPageSize {
		limit = maxPageSize
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	page := &LedgerPage{Entries: []walletdto.LedgerModel{}}

	if err := r.db.QueryRow(ctx,
		`SELECT COUNT(*) FROM public.ledger_entries WHERE user_id = $1`,
		userID,
	).Scan(&page.Total); err != nil {
		return nil, apperror.DB("failed to count ledger entries", err)
	}

	query := `
		SELECT id, user_id, related_user_id, amount, entry_type, meta, created_at
		FROM public.ledger_entries
		WHERE user_id = $1`
	args := []any{userID}

	if strings.TrimSpace(cursor) != "" {
		cursorTime, cursorID, derr := DecodeCursor(cursor)
		if derr != nil {
			return nil, apperror.Validation("invalid cursor", nil, derr)
		}
		query += ` AND (created_at, id) < ($2::timestamptz, $3::bigint)`
		args = append(args, cursorTime, cursorID)
	}

	// Fetch one extra row to decide whether a next page exists.
	query += ` ORDER BY created_at DESC, id DESC LIMIT $` + strconv.Itoa(len(args)+1)
	args = append(args, limit+1)

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, apperror.DB("failed to query ledger page", err)
	}
	defer rows.Close()

	entries := make([]walletdto.LedgerModel, 0, limit+1)
	for rows.Next() {
		var e walletdto.LedgerModel
		if err := rows.Scan(&e.ID, &e.UserID, &e.RefUserID, &e.Amount,
			&e.EntryType, &e.Meta, &e.CreatedAt); err != nil {
			return nil, apperror.DB("failed to scan ledger entry", err)
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, apperror.DB("error while reading ledger entries", err)
	}

	if len(entries) > limit {
		last := entries[limit-1]
		page.NextCursor = EncodeCursor(last.CreatedAt, last.ID)
		entries = entries[:limit]
	}
	page.Entries = entries
	return page, nil
}
