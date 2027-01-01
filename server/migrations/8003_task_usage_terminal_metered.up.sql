-- When the terminal usage report for a (task, provider, model) row was first
-- metered. The daemon retries the terminal report across server outages, and a
-- retry whose earlier attempt was processed but lost its response must not add
-- the same tokens to the additive usage metrics again; claiming this column is
-- what makes the metering once-only. Snapshots never set it.
--
-- Nullable with no default, so this is a metadata-only change. Bound lock
-- acquisition so a busy task_usage table fails fast and the migration retries
-- instead of queueing an ACCESS EXCLUSIVE lock.
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '10s';

ALTER TABLE task_usage
    ADD COLUMN IF NOT EXISTS terminal_metered_at TIMESTAMPTZ NULL;
