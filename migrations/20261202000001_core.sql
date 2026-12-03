-- Core identity rows and server-held secrets.
-- Daftpunk has exactly one operator and one organisation; both are created at startup if missing.

CREATE TABLE organisations (
    id          uuid PRIMARY KEY,
    name        text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE operators (
    id              uuid PRIMARY KEY,
    organisation_id uuid NOT NULL REFERENCES organisations(id),
    github_login    text NOT NULL DEFAULT '',
    display_name    text NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now()
);

-- Secrets the server creates once and keeps, such as the key that signs dispatched worker credentials.
CREATE TABLE server_credentials (
    name        text PRIMARY KEY,
    secret      bytea NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- One-time install steps (for example seeding the worker library) so they never repeat.
CREATE TABLE install_state (
    key         text PRIMARY KEY,
    done_at     timestamptz NOT NULL DEFAULT now()
);
