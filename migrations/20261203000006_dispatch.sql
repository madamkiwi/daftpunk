-- The dispatcher (stage 8, second part): ticket worktrees, worker escalations, and the run behind
-- each phase attempt.

-- One row per worktree daftpunk created for a ticket. The branch is deleted with the worktree only
-- when daftpunk created it and every commit on it is already on the remote (design rule R5).
CREATE TABLE ticket_worktrees (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ticket_id       uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    repo_owner      text NOT NULL,
    repo_name       text NOT NULL,
    path            text NOT NULL,
    source          text NOT NULL,
    branch          text NOT NULL,
    base            text NOT NULL,
    -- The freshly fetched base commit the branch was cut from.
    base_commit     text NOT NULL,
    created_branch  boolean NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    removed_at      timestamptz,
    -- Why the worktree or its branch was kept, when cleanup preserved it.
    preserved       text NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX ticket_worktrees_active_idx ON ticket_worktrees (ticket_id) WHERE removed_at IS NULL;

-- A question a worker escalated, and the operator's answer. Answers go into the next attempt's
-- prompt.
CREATE TABLE escalations (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ticket_id    uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    attempt_id   uuid NOT NULL REFERENCES phase_attempts(id) ON DELETE CASCADE,
    phase_key    text NOT NULL,
    question     text NOT NULL,
    answer       text NOT NULL DEFAULT '',
    asked_at     timestamptz NOT NULL DEFAULT now(),
    answered_at  timestamptz
);

CREATE INDEX escalations_ticket_idx ON escalations (ticket_id, asked_at);

ALTER TABLE phase_attempts
    -- How many times a worker exited without submitting on this attempt.
    ADD COLUMN exits integer NOT NULL DEFAULT 0,
    -- The run currently working the attempt.
    ADD COLUMN run_id uuid REFERENCES runs(id) ON DELETE SET NULL;

ALTER TABLE tickets ADD COLUMN branch text NOT NULL DEFAULT '';

CREATE TRIGGER ticket_worktrees_activity AFTER INSERT OR UPDATE OR DELETE ON ticket_worktrees
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
CREATE TRIGGER escalations_activity AFTER INSERT OR UPDATE OR DELETE ON escalations
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
