-- A command the operator marked safeToRepeat may run again after a failure that is not its fault.
-- retries counts the runs so far beyond the first; retry_at is when a waiting attempt may start
-- again. A ready attempt with a retry_at in the future is not given a worker.
ALTER TABLE phase_attempts ADD COLUMN retries integer NOT NULL DEFAULT 0, ADD COLUMN retry_at timestamptz;
