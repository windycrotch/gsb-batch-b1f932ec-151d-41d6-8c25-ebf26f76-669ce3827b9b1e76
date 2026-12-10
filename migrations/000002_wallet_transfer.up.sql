-- 000002_wallet_transfer.up.sql
--
-- Wallet domain schema supporting atomic, paired, idempotent transfers.
--
-- Design invariants:
--   * currencies is the authoritative list of valid currency codes.
--   * wallets holds one non-negative balance per (user_id, currency_code);
--     the CHECK (balance >= 0) is the last line of defense against overdraft.
--   * ledger_entries is an append-only double-entry-style ledger. Every transfer
--     writes exactly two rows sharing transfer_id (one signed debit, one credit).
--   * transfers records one logical transfer per idempotency key. The unique
--     index on idem_key makes duplicate concurrent/retried submissions collapse
--     to a single committed transfer. Natural keys (from,to,amount,currency)
--     are fingerprinted, so identical requests inside the dedup window are
--     treated as retries; older fingerprints are purged to allow genuine repeat
--     transfers after the window.

CREATE TABLE IF NOT EXISTS public.currencies (
    code       VARCHAR(16) PRIMARY KEY,
    name       VARCHAR(64) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Seed the currency used by the wallet API examples.
INSERT INTO public.currencies (code, name)
VALUES ('COIN', 'Coin')
ON CONFLICT (code) DO NOTHING;

CREATE TABLE IF NOT EXISTS public.wallets (
    id            BIGSERIAL PRIMARY KEY,
    user_id       BIGINT NOT NULL,
    currency_code VARCHAR(16) NOT NULL REFERENCES public.currencies (code),
    balance       BIGINT NOT NULL DEFAULT 0 CHECK (balance >= 0),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT wallets_user_currency_key UNIQUE (user_id, currency_code)
);

CREATE INDEX IF NOT EXISTS idx_wallets_currency_code
    ON public.wallets (currency_code);

CREATE TABLE IF NOT EXISTS public.ledger_entries (
    id              BIGSERIAL PRIMARY KEY,
    user_id         BIGINT NOT NULL,
    related_user_id BIGINT,
    currency_code   VARCHAR(16) NOT NULL REFERENCES public.currencies (code),
    entry_type      VARCHAR(32) NOT NULL,
    amount          BIGINT NOT NULL,
    type            VARCHAR(32) NOT NULL DEFAULT 'transfer',
    transfer_id     BIGINT,
    idem_key        VARCHAR(128),
    meta            JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT ledger_entries_amount_nonzero CHECK (amount <> 0)
);

-- Stable reverse-chronological lookup for a user's ledger (tie-break by id).
CREATE INDEX IF NOT EXISTS idx_ledger_entries_user_time
    ON public.ledger_entries (user_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_ledger_entries_transfer
    ON public.ledger_entries (transfer_id)
    WHERE transfer_id IS NOT NULL;

-- Exactly one ledger row per user per transfer (the two paired legs).
CREATE UNIQUE INDEX IF NOT EXISTS uq_ledger_entries_transfer_side
    ON public.ledger_entries (transfer_id, user_id)
    WHERE transfer_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS public.transfers (
    id            BIGSERIAL PRIMARY KEY,
    idem_key      VARCHAR(128) NOT NULL,
    from_user_id  BIGINT NOT NULL,
    to_user_id    BIGINT NOT NULL,
    currency_code VARCHAR(16) NOT NULL REFERENCES public.currencies (code),
    amount        BIGINT NOT NULL CHECK (amount > 0),
    status        VARCHAR(16) NOT NULL DEFAULT 'committed',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT transfers_no_self CHECK (from_user_id <> to_user_id)
);

-- One logical transfer per idempotency fingerprint (windowed purging allows
-- the same natural tuple to be transferred again after the dedup window).
CREATE UNIQUE INDEX IF NOT EXISTS uq_transfers_idem_key
    ON public.transfers (idem_key);

CREATE INDEX IF NOT EXISTS idx_transfers_from_user
    ON public.transfers (from_user_id, created_at DESC);

CREATE INDEX IF NOT EXISTS idx_transfers_to_user
    ON public.transfers (to_user_id, created_at DESC);
