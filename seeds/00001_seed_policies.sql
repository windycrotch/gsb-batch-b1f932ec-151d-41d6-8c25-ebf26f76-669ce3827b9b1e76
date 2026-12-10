-- Policies for the resources defined in internal/shared/constants.
-- permit_ttl and max_permit_ttl are in seconds, max_wait_duration in milliseconds.
-- Safe to re-run: existing policies (same name) are left untouched.

-- +goose Up
INSERT INTO policies (
    name, description,
    global_limit, default_product_limit, default_tenant_limit,
    permit_ttl, allow_renewal, max_permit_ttl,
    waiting_enabled, max_wait_duration, max_waiters
) VALUES
    ('pdf-parsing',          'Parsing uploaded PDF files',            30, 15, 3, 120, TRUE, 600,  TRUE,  5000,  100),
    ('embedding-generation', 'Generating embeddings for documents',   20, 10, 2, 180, TRUE, 900,  TRUE,  5000,  50),
    ('database-export',      'Exporting tenant data from the database', 20, 5, 2, 300, TRUE, 1800, FALSE, 10000, 30)
ON CONFLICT (name) DO NOTHING;

-- +goose Down
DELETE FROM policies WHERE name IN ('pdf-parsing', 'embedding-generation', 'database-export');
