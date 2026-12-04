-- Reports (stage 9, third part): project status updates. Each report is built from daftpunk's own
-- data, can be previewed and edited, and is posted to the GitHub Project only when the operator
-- turns posting on and asks.

CREATE TABLE project_reports (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id  uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    kind        text NOT NULL DEFAULT 'status_update',
    -- The window the report covers: since the last posted update, until it was built.
    since       timestamptz NOT NULL,
    until       timestamptz NOT NULL,
    -- ON_TRACK, AT_RISK, OFF_TRACK, INACTIVE, or COMPLETE. suggested is what daftpunk proposed.
    health      text NOT NULL,
    suggested   text NOT NULL,
    body        text NOT NULL,
    -- posted, rejected (GitHub refused; not retried), or unknown (GitHub may have posted; not
    -- retried until the operator asks).
    state       text NOT NULL CHECK (state IN ('posted', 'rejected', 'unknown')),
    github_id   text NOT NULL DEFAULT '',
    error       text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    posted_at   timestamptz
);

CREATE INDEX project_reports_project_idx ON project_reports (project_id, created_at DESC);

CREATE TRIGGER project_reports_activity AFTER INSERT OR UPDATE OR DELETE ON project_reports
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
