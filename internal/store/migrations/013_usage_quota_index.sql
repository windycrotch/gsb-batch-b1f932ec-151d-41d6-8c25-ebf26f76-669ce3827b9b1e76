-- Per-user hourly usage reporting.
-- The quota window is restored from the number of the user's item_access
-- rows in the current clock-hour bucket (Store.CountItemAccessWindow) when
-- the in-process gate starts or after a restart; this index keeps that
-- count a narrow range scan and also supports the per-user history.
CREATE INDEX IF NOT EXISTS item_access_user_at ON item_access (user_id, at);

-- Approvals are consumed once by an atomic pending -> decided transition
-- (SELECT ... FOR UPDATE plus a conditional UPDATE in Store.TakeApproval).
-- The existing approvals_pending (status, requested_at) index already
-- supports the 24-hour expiry sweep and the waiting queue.
