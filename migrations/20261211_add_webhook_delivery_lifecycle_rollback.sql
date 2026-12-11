-- Rollback: 20261211_add_webhook_delivery_lifecycle
-- Description: Remove the lifecycle/dedup columns and their indexes. Delivery
--              history rows themselves are preserved; only the scheduling
--              metadata added for durable redeliveries is dropped.

BEGIN;

DROP INDEX IF EXISTS idx_webhook_deliveries_active_dedup;
DROP INDEX IF EXISTS idx_webhook_deliveries_endpoint_status;
DROP INDEX IF EXISTS idx_webhook_deliveries_next_retry;
DROP INDEX IF EXISTS idx_webhook_deliveries_status;

ALTER TABLE webhook_deliveries
    DROP CONSTRAINT IF EXISTS chk_webhook_delivery_status;

ALTER TABLE webhook_deliveries
    DROP COLUMN IF EXISTS updated_at,
    DROP COLUMN IF EXISTS dedup_key,
    DROP COLUMN IF EXISTS status;

DELETE FROM schema_migrations WHERE version = '20261211_add_webhook_delivery_lifecycle';

COMMIT;
