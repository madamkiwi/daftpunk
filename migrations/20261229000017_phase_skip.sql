-- A phase a command's exit code skipped is recorded as skipped, not as approved or succeeded.
ALTER TABLE phase_attempts DROP CONSTRAINT phase_attempts_status_check;
ALTER TABLE phase_attempts ADD CONSTRAINT phase_attempts_status_check
    CHECK (status IN ('ready', 'running', 'blocked', 'failed', 'succeeded', 'cancelled', 'skipped'));
