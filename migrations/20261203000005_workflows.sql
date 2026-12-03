-- Tickets, workflows, and the workflow engine (stage 8, first part). Nothing here runs Claude Code;
-- the dispatcher arrives next and claims phases that this engine marks ready.

-- A workflow is a named, ordered list of phases. Editing it adds a version; a ticket pins the
-- version it started with, so a later edit never changes work in progress.
CREATE TABLE workflows (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name        text NOT NULL UNIQUE,
    description text NOT NULL DEFAULT '',
    -- true for the templates daftpunk ships. They can be copied, not edited.
    builtin     boolean NOT NULL DEFAULT false,
    archived    boolean NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE workflow_versions (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    workflow_id uuid NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    version     integer NOT NULL,
    -- The phases as JSON; see internal/workflow for the shape.
    phases      jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workflow_id, version)
);

-- A work stream groups tickets under a plan written in Markdown. It does not replace dependency
-- edges.
CREATE TABLE work_streams (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id  uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    title       text NOT NULL,
    plan        text NOT NULL DEFAULT '',
    -- Used only in stream_branch delivery mode; trunk mode merges tickets straight to the base.
    branch      text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

ALTER TABLE tickets
    -- The ticket's contract, kept locally until stage 9 writes it back to the issue.
    ADD COLUMN objective           text NOT NULL DEFAULT '',
    ADD COLUMN success_criteria    text NOT NULL DEFAULT '',
    ADD COLUMN acceptance_test     text NOT NULL DEFAULT '',
    ADD COLUMN context             text NOT NULL DEFAULT '',
    -- Outputs recorded by phases, by phase key.
    ADD COLUMN outputs             jsonb NOT NULL DEFAULT '{}',
    ADD COLUMN work_stream_id      uuid REFERENCES work_streams(id) ON DELETE SET NULL,
    -- The pinned workflow version and the position in it.
    ADD COLUMN workflow_version_id uuid REFERENCES workflow_versions(id),
    -- none, attached (not started), in_progress, finished, or cancelled.
    ADD COLUMN workflow_status     text NOT NULL DEFAULT 'none'
        CHECK (workflow_status IN ('none', 'attached', 'in_progress', 'finished', 'cancelled')),
    -- Each attach starts a new run; phase attempts belong to one run.
    ADD COLUMN workflow_run        integer NOT NULL DEFAULT 0,
    ADD COLUMN current_phase       text NOT NULL DEFAULT '',
    ADD COLUMN phase_status        text NOT NULL DEFAULT ''
        CHECK (phase_status IN ('', 'ready', 'running', 'blocked', 'failed')),
    ADD COLUMN phase_attempt_id    uuid,
    ADD COLUMN blocked_reason      text NOT NULL DEFAULT '',
    ADD COLUMN started_at          timestamptz;

-- One row each time a phase becomes current. Approvals, outputs, and errors belong to an attempt,
-- so an approval for an old attempt can never apply to a new one.
CREATE TABLE phase_attempts (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    ticket_id    uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    run          integer NOT NULL,
    phase_key    text NOT NULL,
    attempt      integer NOT NULL,
    status       text NOT NULL CHECK (status IN ('ready', 'running', 'blocked', 'failed', 'succeeded', 'cancelled')),
    output       jsonb NOT NULL DEFAULT '{}',
    error        text NOT NULL DEFAULT '',
    approved_at  timestamptz,
    started_at   timestamptz,
    finished_at  timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (ticket_id, run, phase_key, attempt)
);

CREATE INDEX phase_attempts_ticket_idx ON phase_attempts (ticket_id, created_at);

ALTER TABLE tickets ADD CONSTRAINT tickets_phase_attempt_fk
    FOREIGN KEY (phase_attempt_id) REFERENCES phase_attempts(id) ON DELETE SET NULL;

-- Every state change and engine step, in order. "closed" is the one event every route to the
-- closed state emits (design rule R6); stage 9's outbound sync acts on it.
CREATE TABLE ticket_events (
    id          bigserial PRIMARY KEY,
    ticket_id   uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    kind        text NOT NULL,
    from_state  text NOT NULL DEFAULT '',
    to_state    text NOT NULL DEFAULT '',
    -- github, operator, workflow, or dispatcher.
    source      text NOT NULL,
    detail      jsonb NOT NULL DEFAULT '{}',
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX ticket_events_ticket_idx ON ticket_events (ticket_id, id);
CREATE INDEX ticket_events_kind_idx ON ticket_events (kind, id);

CREATE TRIGGER workflows_activity AFTER INSERT OR UPDATE OR DELETE ON workflows
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
CREATE TRIGGER workflow_versions_activity AFTER INSERT OR UPDATE OR DELETE ON workflow_versions
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
CREATE TRIGGER work_streams_activity AFTER INSERT OR UPDATE OR DELETE ON work_streams
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
CREATE TRIGGER phase_attempts_activity AFTER INSERT OR UPDATE OR DELETE ON phase_attempts
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
CREATE TRIGGER ticket_events_activity AFTER INSERT ON ticket_events
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
