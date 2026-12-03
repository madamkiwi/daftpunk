-- Outbound sync, first part: tickets created in daftpunk, and filing them as GitHub issues.

-- A "local" ticket was created in daftpunk and has no issue yet. Filing turns it into an issue
-- ticket on the project, keeping the same row.
ALTER TABLE tickets DROP CONSTRAINT tickets_kind_check;
ALTER TABLE tickets ADD CONSTRAINT tickets_kind_check CHECK (kind IN ('issue', 'draft', 'local'));

ALTER TABLE tickets
    -- The Before and After parts of the issue body daftpunk files.
    ADD COLUMN before_text text NOT NULL DEFAULT '',
    ADD COLUMN after_text  text NOT NULL DEFAULT '',
    -- Filing: '' (not asked), pending, filed, rejected (GitHub refused; not retried), or unknown
    -- (GitHub may have acted; not retried automatically).
    ADD COLUMN file_state  text NOT NULL DEFAULT ''
        CHECK (file_state IN ('', 'pending', 'filed', 'rejected', 'unknown')),
    ADD COLUMN file_error  text NOT NULL DEFAULT '',
    ADD COLUMN filed_at    timestamptz;
