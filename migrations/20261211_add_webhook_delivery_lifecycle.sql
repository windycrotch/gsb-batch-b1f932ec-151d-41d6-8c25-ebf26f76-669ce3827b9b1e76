-- Migration: 20261211_add_webhook_delivery_lifecycle
-- Description: Durable lifecycle and single-flight deduplication for manual
--              redeliveries.
--                * status tracks the scheduling state of each row
--                  (queued|in_flight|scheduled|succeeded|dead);
--                * dedup_key is the sha256 hex digest of the payload, scoped to
--                  an endpoint;
--                * a partial unique index allows at most one ACTIVE row
--                  (queued/in_flight/scheduled) per (endpoint_id, dedup_key),
--                  so concurrent or repeated "retry" clicks can never create two
--                  equivalent in-flight deliveries, even across processes;
--                * updated_at records the last lifecycle transition.
--              Rows are inserted in 'queued' before any HTTP work starts, which
--              makes every redelivery durable across restarts: the background
--              worker picks queued rows up again on the next process start.

BEGIN;

ALTER TABLE webhook_deliveries
    ADD COLUMN IF NOT EXISTS status    VARCHAR(20) NOT NULL DEFAULT 'queued',
    ADD COLUMN IF NOT EXISTS dedup_key CHAR(64)    NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW();

-- Backfill: rows written before this migration have a concrete HTTP outcome.
-- Terminal failures become 'dead' (or 'scheduled' when a retry is still pending),
-- successes become 'succeeded'. dedup_key is derived from the stored payload so
-- the unique index below is valid from the moment it is created.
UPDATE webhook_deliveries
SET dedup_key = encode(sha256(payload::bytea), 'hex')
WHERE dedup_key = '';

UPDATE webhook_deliveries
SET status = CASE
    WHEN success THEN 'succeeded'
    WHEN next_retry_at IS NOT NULL THEN 'scheduled'
    ELSE 'dead'
END
WHERE status = 'queued';

-- Worker scans by lifecycle state and next retry time.
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_status
    ON webhook_deliveries (status);

CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_next_retry
    ON webhook_deliveries (next_retry_at)
    WHERE status = 'scheduled';

-- Endpoint-scoped status lookups (the "retry all failed" scan and the delivery
-- log filters). Leading with endpoint_id keeps the scan bounded to one endpoint,
-- even when a single endpoint accumulates a long failure history.
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_endpoint_status
    ON webhook_deliveries (endpoint_id, status, created_at DESC);

-- Single-flight guarantee: one active attempt per endpoint + event payload.
-- Terminal rows (succeeded/dead) are excluded, so the same event can be
-- redelivered again after the previous attempt has finished.
CREATE UNIQUE INDEX IF NOT EXISTS idx_webhook_deliveries_active_dedup
    ON webhook_deliveries (endpoint_id, dedup_key)
    WHERE status IN ('queued', 'in_flight', 'scheduled');

ALTER TABLE webhook_deliveries
    DROP CONSTRAINT IF EXISTS chk_webhook_delivery_status;

ALTER TABLE webhook_deliveries
    ADD CONSTRAINT chk_webhook_delivery_status
    CHECK (status IN ('queued', 'in_flight', 'scheduled', 'succeeded', 'dead'));

INSERT INTO schema_migrations (version, name, applied_at, success)
VALUES (
    '20261211_add_webhook_delivery_lifecycle',
    'Add delivery lifecycle status, dedup key and single-flight index',
    NOW(),
    TRUE
)
ON CONFLICT (version) DO NOTHING;

COMMIT;
