-- GitHub Issues and Projects sync, read-only. A followed GitHub Project becomes a project; each
-- item on it becomes a ticket. GitHub is the source of truth: these rows are a copy plus the state
-- daftpunk derives from it. Nothing here is written back to GitHub in this stage.

CREATE TABLE projects (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    -- The GitHub Project's node ID (PVT_...).
    github_id         text NOT NULL UNIQUE,
    owner             text NOT NULL,
    owner_type        text NOT NULL DEFAULT '',
    number            integer NOT NULL,
    title             text NOT NULL DEFAULT '',
    url               text NOT NULL DEFAULT '',
    closed            boolean NOT NULL DEFAULT false,
    -- false once the operator stops following it. Rows are kept, so following it again keeps
    -- the operator's mapping corrections.
    followed          boolean NOT NULL DEFAULT true,
    -- Every project starts with dispatch off; the dispatcher arrives in stage 8.
    dispatch_enabled  boolean NOT NULL DEFAULT false,
    -- The Status field and its options as last read: [{"id": "...", "name": "..."}].
    status_field_id   text NOT NULL DEFAULT '',
    status_options    jsonb NOT NULL DEFAULT '[]',
    -- Operator corrections to the state mapping: {"<status option name>": "<ticket state>"}.
    state_map         jsonb NOT NULL DEFAULT '{}',
    last_synced_at    timestamptz,
    sync_error        text NOT NULL DEFAULT '',
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    UNIQUE (owner, number)
);

-- The repositories a project's issues live in. One is primary: the operator's choice, otherwise
-- the repository with the most issues.
CREATE TABLE project_repos (
    project_id   uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo_owner   text NOT NULL,
    repo_name    text NOT NULL,
    issue_count  integer NOT NULL DEFAULT 0,
    is_primary   boolean NOT NULL DEFAULT false,
    -- true when the operator chose the primary repository; the sync then leaves it alone.
    primary_chosen boolean NOT NULL DEFAULT false,
    PRIMARY KEY (project_id, repo_owner, repo_name)
);

CREATE TABLE tickets (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id         uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- The project item's node ID (PVTI_...). A draft item that is later converted to an issue
    -- keeps its item ID, so the ticket follows it.
    item_id            text NOT NULL,
    -- "issue", or "draft" for a draft item, which has a title but no issue and is never
    -- dispatched.
    kind               text NOT NULL CHECK (kind IN ('issue', 'draft')),
    issue_node_id      text NOT NULL DEFAULT '',
    repo_owner         text NOT NULL DEFAULT '',
    repo_name          text NOT NULL DEFAULT '',
    issue_number       integer,
    url                text NOT NULL DEFAULT '',
    title              text NOT NULL DEFAULT '',
    body               text NOT NULL DEFAULT '',
    -- "open" or "closed" for an issue, empty for a draft item.
    issue_state        text NOT NULL DEFAULT '',
    state_reason       text NOT NULL DEFAULT '',
    -- The Status field option as read from GitHub, empty when unset.
    status_option      text NOT NULL DEFAULT '',
    state              text NOT NULL DEFAULT 'draft' CHECK (state IN
        ('draft', 'planning', 'awaiting_input', 'executing', 'awaiting_validation', 'validated', 'closed')),
    priority           text NOT NULL DEFAULT 'P2' CHECK (priority IN ('P0', 'P1', 'P2', 'P3')),
    type               text NOT NULL DEFAULT 'task',
    assignees          text[] NOT NULL DEFAULT '{}',
    labels             text[] NOT NULL DEFAULT '{}',
    -- Every other project field value by field name, as text.
    fields             jsonb NOT NULL DEFAULT '{}',
    -- The parent issue as "owner/repo#number", when this issue is a sub-issue.
    parent_ref         text NOT NULL DEFAULT '',
    -- The Status option and issue state seen on the previous sync. An incoming value changes
    -- the ticket's state only when it differs from these, so a value daftpunk itself wrote, or an
    -- unchanged one, never moves the ticket (design rule R8).
    status_seen        text NOT NULL DEFAULT '',
    issue_state_seen   text NOT NULL DEFAULT '',
    -- A hash of everything copied from GitHub, so an unchanged item is not rewritten.
    fingerprint        text NOT NULL DEFAULT '',
    archived           boolean NOT NULL DEFAULT false,
    -- Set when the item is no longer on the project. The row is kept.
    removed_at         timestamptz,
    github_updated_at  timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    UNIQUE (project_id, item_id)
);

CREATE INDEX tickets_issue_idx ON tickets (repo_owner, repo_name, issue_number) WHERE issue_number IS NOT NULL;
CREATE INDEX tickets_project_state_idx ON tickets (project_id, state);

-- GitHub's own blocked-by relationships. The blocking issue may be on no followed project, so it
-- is stored by address, with its open or closed state as last read; blocker_ticket_id is filled
-- when it is a ticket here.
CREATE TABLE ticket_dependencies (
    ticket_id          uuid NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    blocker_owner      text NOT NULL,
    blocker_repo       text NOT NULL,
    blocker_number     integer NOT NULL,
    blocker_state      text NOT NULL DEFAULT '',
    blocker_title      text NOT NULL DEFAULT '',
    blocker_ticket_id  uuid REFERENCES tickets(id) ON DELETE SET NULL,
    PRIMARY KEY (ticket_id, blocker_owner, blocker_repo, blocker_number)
);

CREATE TRIGGER projects_activity AFTER INSERT OR UPDATE OR DELETE ON projects
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
CREATE TRIGGER project_repos_activity AFTER INSERT OR UPDATE OR DELETE ON project_repos
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
CREATE TRIGGER tickets_activity AFTER INSERT OR UPDATE OR DELETE ON tickets
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
CREATE TRIGGER ticket_dependencies_activity AFTER INSERT OR UPDATE OR DELETE ON ticket_dependencies
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('tickets');
