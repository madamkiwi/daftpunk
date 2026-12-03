-- Durable record of every harness run. Live progress is kept in memory; this row keeps the outcome.

CREATE TABLE runs (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind                text NOT NULL,
    subject             text NOT NULL DEFAULT '',
    role                text NOT NULL DEFAULT '',
    worker_id           uuid REFERENCES workers(id) ON DELETE SET NULL,
    status              text NOT NULL CHECK (status IN
                          ('queued', 'waiting_plan_limit', 'running', 'succeeded', 'failed', 'interrupted', 'cancelled')),
    claude_session_id   text NOT NULL DEFAULT '',
    model               text NOT NULL DEFAULT '',
    usage               jsonb NOT NULL DEFAULT '{}'::jsonb,
    cost_usd            numeric(12, 6) NOT NULL DEFAULT 0,
    turns               integer NOT NULL DEFAULT 0,
    error               text NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    started_at          timestamptz,
    finished_at         timestamptz
);

CREATE INDEX runs_created_at_idx ON runs (created_at DESC);
CREATE INDEX runs_status_idx ON runs (status) WHERE status IN ('queued', 'waiting_plan_limit', 'running');
