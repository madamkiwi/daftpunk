-- Sessions: an index of Claude Code transcripts under the Claude projects folder, built by a
-- read-only collector. Only metadata, counts, and the operator's own prompts are kept; assistant
-- text, reasoning, tool arguments, and tool results stay in the transcript file, which is
-- referenced by path.

CREATE TABLE sessions (
    -- The Claude Code session ID, or "<parent session ID>:<agent ID>" for a subagent transcript.
    id                 text PRIMARY KEY,
    parent_id          text NOT NULL DEFAULT '',
    -- interactive, automation (headless runs daftpunk did not start), dispatched (started by
    -- daftpunk), or subagent. An origin only ever moves up that list, never back down.
    origin             text NOT NULL CHECK (origin IN ('interactive', 'automation', 'dispatched', 'subagent')),
    transcript_path    text NOT NULL,
    cwd                text NOT NULL DEFAULT '',
    repo_owner         text NOT NULL DEFAULT '',
    repo_name          text NOT NULL DEFAULT '',
    branch             text NOT NULL DEFAULT '',
    model              text NOT NULL DEFAULT '',
    entrypoint         text NOT NULL DEFAULT '',
    version            text NOT NULL DEFAULT '',
    title              text NOT NULL DEFAULT '',
    started_at         timestamptz,
    last_activity_at   timestamptz,
    -- Counters only grow.
    prompts            integer NOT NULL DEFAULT 0,
    messages           integer NOT NULL DEFAULT 0,
    tool_calls         integer NOT NULL DEFAULT 0,
    input_tokens       bigint NOT NULL DEFAULT 0,
    output_tokens      bigint NOT NULL DEFAULT 0,
    cache_read_tokens  bigint NOT NULL DEFAULT 0,
    cache_write_tokens bigint NOT NULL DEFAULT 0,
    -- The daftpunk run that started this session, when there is one.
    run_id             uuid REFERENCES runs(id) ON DELETE SET NULL,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX sessions_activity_idx ON sessions (last_activity_at DESC NULLS LAST);
CREATE INDEX sessions_parent_idx ON sessions (parent_id) WHERE parent_id <> '';
CREATE INDEX sessions_repo_idx ON sessions (repo_owner, repo_name);

-- The operator's own prompts, in order. Subagent sessions have none: their prompts come from the
-- parent agent, not the operator.
CREATE TABLE session_prompts (
    session_id  text NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    position    integer NOT NULL,
    text        text NOT NULL,
    sent_at     timestamptz,
    PRIMARY KEY (session_id, position)
);

-- Links from a session to a pull request or issue. Inferred links come from the transcript
-- (addresses or owner/repo#number in prompts, an issue number at the start of the branch name,
-- or a pull request Claude Code recorded creating). Links made by daftpunk or by the operator are
-- not inferred, and an inferred link never replaces one of those.
CREATE TABLE session_links (
    session_id  text NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    repo_owner  text NOT NULL,
    repo_name   text NOT NULL,
    number      integer NOT NULL,
    -- pull_request, issue, or reference (an owner/repo#number that could be either).
    kind        text NOT NULL CHECK (kind IN ('pull_request', 'issue', 'reference')),
    -- prompt, branch, pr_link (inferred); daftpunk, operator (made explicitly).
    source      text NOT NULL CHECK (source IN ('prompt', 'branch', 'pr_link', 'daftpunk', 'operator')),
    inferred    boolean NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (session_id, repo_owner, repo_name, number)
);

CREATE INDEX session_links_target_idx ON session_links (repo_owner, repo_name, number);

-- How far the collector has read each transcript file, so each pass reads only new lines.
CREATE TABLE session_files (
    path             text PRIMARY KEY,
    session_id       text NOT NULL,
    size             bigint NOT NULL DEFAULT 0,
    read_offset      bigint NOT NULL DEFAULT 0,
    mtime            timestamptz,
    -- The assistant message being read when the last pass stopped, and the usage already
    -- counted for it, so a message split across passes is counted once.
    last_message_id  text NOT NULL DEFAULT '',
    last_usage       jsonb NOT NULL DEFAULT '{}',
    updated_at       timestamptz NOT NULL DEFAULT now()
);
