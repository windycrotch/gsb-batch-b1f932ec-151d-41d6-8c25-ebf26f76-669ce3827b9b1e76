# Wallet transfer — atomicity, concurrency and idempotency

This document describes the repaired `POST /wallet/transfer` flow and how to
verify it. The implementation lives in `internal/modules/wallet/`.

## Guarantees

A transfer is **one ACID transaction** (`WalletRepository.TransferTx`):

1. the currency must exist in `currencies` (otherwise `400`, nothing written);
2. the idempotency fingerprint is claimed in `transfers` (unique `idem_key`);
3. the receiver wallet is credited (upsert, creating the wallet if absent);
4. **both** ledger legs are inserted in one statement, sharing `transfer_id`:
   - sender:   `entry_type='gift_out'`, `amount = -N`;
   - receiver: `entry_type='gift_in'`,  `amount = +N`;
5. the sender wallet is debited with a conditional update
   `... WHERE balance >= N RETURNING balance`, which takes the row lock, checks
   the locked balance and debits atomically;
6. commit.

Any error at any step rolls back the balance changes, the `transfers` row and
both ledger rows — there is no half transfer. The `wallets.balance CHECK
(balance >= 0)` constraint is the final overdraft guard.

Because the sender debit is the last write and is a single locked conditional
update, concurrent transfers on the same sender serialize on the row lock and
can never overdraw; the sum of all wallet balances is conserved. Deadlocks
(`40P01`), serialization failures (`40001`), query cancellation and connection
failures are retried with the same idempotency key (the retry either runs once
more or observes the already-committed transfer).

## Idempotency / duplicate submission

- Without a client key, the idempotency key is a SHA-256 fingerprint of
  `(from_user_id, to_user_id, amount, currency_code)`. Identical requests
  arriving within the dedup window (default **60s**, override with
  `WALLET_IDEMPOTENCY_WINDOW_SECONDS`) collapse to the first committed transfer:
  the unique index `uq_transfers_idem_key` makes concurrent duplicates race
  safely, and losers return `{ duplicated: true, transfer_id }` without writing
  a second pair. Fingerprint rows older than the window are purged inside the
  transaction, so the same tuple can be transferred again later.
- A client may send `Idempotency-Key` header or `idempotency_key` in the body;
  that key is hashed and used as the identity (safe for load generators that
  fire many independent fixed-amount transfers on the same tuple).

## Pagination stability (A8)

`GET /wallet/ledger` supports keyset pagination in addition to `limit/offset`:

- first page (no `cursor`, `offset=0`) and every `?cursor=<next_cursor>` call
  use `WHERE (created_at, id) < ($1, $2) ORDER BY created_at DESC, id DESC
  LIMIT n+1`;
- the response includes `next_cursor` (opaque base64 of `created_at|id`);
- because the cursor is a stable position in the total order, new transfers
  inserted while paging never cause a row to repeat or be skipped.

The legacy `limit/offset` path is retained for `offset > 0`; ordering there is
`created_at DESC, id DESC` with a deterministic tie-break.

## Schema

Canonical DDL:

- `migrations/000002_wallet_transfer.up.sql` (and `.down.sql`)
- the wallet section appended to `schema.sql` (UTF-8)

The server also calls `WalletRepository.EnsureSchema` on startup, which is
idempotent (`CREATE TABLE/INDEX IF NOT EXISTS`, `ADD COLUMN IF NOT EXISTS`) and
seeds the `COIN` currency.

## Verification

A real-PostgreSQL acceptance suite covering A1–A8 plus the 50-concurrency
latency budget lives in `test/walletaccept/`. It skips unless explicitly
enabled so plain `go test ./...` stays green without a database:

```bash
# any reachable PostgreSQL 15+ with an empty database
export WALLET_ACCEPTANCE_VERIFY=1
export WALLET_TEST_DSN='postgres://postgres@127.0.0.1:5432/wallet_test?sslmode=disable'
go test ./test/walletaccept/... -v -race -count=1
```

The probe commands from the task contract can also be run against tests added
under `internal/modules/wallet/`:

```bash
go test ./internal/modules/wallet/... -run Transfer -count=1
go test ./internal/modules/wallet/... -run Concurrent -race -count=5
go test ./internal/modules/wallet/... -bench Transfer -benchtime=50x -count=3
```
