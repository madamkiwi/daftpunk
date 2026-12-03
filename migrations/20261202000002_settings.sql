-- Operator settings, the worker library, and prompt overrides.

-- Exactly one row holds every operator setting as JSON. Environment variables only supply
-- defaults until this row exists.
CREATE TABLE operator_settings (
    id          smallint PRIMARY KEY CHECK (id = 1),
    data        jsonb NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now()
);

-- A worker is a configured harness profile: which model runs, how hard it thinks, what it may
-- spend, which tools it gets, and the standing instructions appended to every role prompt.
CREATE TABLE workers (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    name            text NOT NULL UNIQUE,
    model           text NOT NULL,
    effort          text NOT NULL DEFAULT '',
    fallback_model  text NOT NULL DEFAULT '',
    max_budget_usd  numeric(10, 2),
    tools           text[],
    instructions    text NOT NULL DEFAULT '',
    enabled         boolean NOT NULL DEFAULT true,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

-- Operator edits to built-in prompts. Deleting a row resets the prompt to its registered default.
CREATE TABLE prompt_overrides (
    key         text PRIMARY KEY,
    body        text NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now()
);
