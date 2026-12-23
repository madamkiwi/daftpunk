-- Outbound sync, second part: commenting on and closing the issue of a ticket whose workflow
-- finished without a pull request.
ALTER TABLE tickets
    -- '' (nothing to do), pending, done, rejected (GitHub refused; not retried), or unknown
    -- (GitHub may have acted; not retried automatically).
    ADD COLUMN close_state text NOT NULL DEFAULT ''
        CHECK (close_state IN ('', 'pending', 'done', 'rejected', 'unknown'));

CREATE INDEX tickets_close_pending_idx ON tickets (id) WHERE close_state = 'pending';
