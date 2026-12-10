-- +goose Up
ALTER TABLE policies ALTER COLUMN id SET DEFAULT gen_random_uuid();
CREATE UNIQUE INDEX idx_policy_name ON policies (name);

-- +goose Down
DROP INDEX IF EXISTS idx_policy_name;
ALTER TABLE policies ALTER COLUMN id DROP DEFAULT;
