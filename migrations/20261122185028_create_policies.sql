-- +goose Up
CREATE TABLE policies (
    id UUID PRIMARY KEY,
    name VARCHAR(255) NOT NULL,
    description TEXT,
    global_limit INT NOT NULL,
    default_product_limit INT NOT NULL,
    default_tenant_limit INT NOT NULL,
    permit_ttl BIGINT NOT NULL,
    allow_renewal BOOLEAN NOT NULL DEFAULT FALSE,
    max_permit_ttl BIGINT NOT NULL,
    waiting_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    max_wait_duration BIGINT NOT NULL DEFAULT 0,
    max_waiters INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- +goose Down
DROP TABLE IF EXISTS policies;