-- Outbound sync, third part: comments on a ticket's issue when its workflow starts, waits for
-- approval, asks a question, or fails. The engine queues a row in the same transaction as the
-- event; the GitHub sync posts it.
CREATE TABLE issue_comments (
    id            bigserial PRIMARY KEY,
    ticket_id     uuid NOT NULL REFERENCES tickets (id) ON DELETE CASCADE,
    event_id      bigint NOT NULL UNIQUE REFERENCES ticket_events (id) ON DELETE CASCADE,
    kind          text NOT NULL CHECK (kind IN ('started', 'approval', 'question', 'failed')),
    attempt_id    uuid,
    escalation_id uuid,
    -- Step name, command name, kind of failure, prompt or question. Never a command's output.
    detail        jsonb NOT NULL DEFAULT '{}',
    -- pending, done, skipped (no longer needed), rejected (GitHub refused; not retried), or
    -- unknown (GitHub may have acted; not retried).
    state         text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'done', 'skipped', 'rejected', 'unknown')),
    error         text NOT NULL DEFAULT '',
    -- A problem was already recorded on the ticket, so a repeated pass does not record it again.
    noted         boolean NOT NULL DEFAULT false,
    created_at    timestamptz NOT NULL DEFAULT now(),
    posted_at     timestamptz
);

CREATE INDEX issue_comments_pending_idx ON issue_comments (id) WHERE state = 'pending';
