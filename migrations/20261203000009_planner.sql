-- The command center (stage 9, second part): one planning conversation per project. Messages,
-- and the planner's runs with the actions each took, are stored separately.

CREATE TABLE planner_conversations (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id  uuid NOT NULL UNIQUE REFERENCES projects(id) ON DELETE CASCADE,
    -- The turn being answered, or empty. A planner credential is valid only for this turn.
    active_turn text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE planner_messages (
    id              bigserial PRIMARY KEY,
    conversation_id uuid NOT NULL REFERENCES planner_conversations(id) ON DELETE CASCADE,
    -- operator, planner, or system (a note from daftpunk, such as a failed run).
    role            text NOT NULL CHECK (role IN ('operator', 'planner', 'system')),
    body            text NOT NULL,
    turn            text NOT NULL DEFAULT '',
    run_id          uuid REFERENCES runs(id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX planner_messages_conversation_idx ON planner_messages (conversation_id, id);

-- What the planner did through its tools in one turn.
CREATE TABLE planner_actions (
    id              bigserial PRIMARY KEY,
    conversation_id uuid NOT NULL REFERENCES planner_conversations(id) ON DELETE CASCADE,
    turn            text NOT NULL,
    kind            text NOT NULL,
    ticket_id       uuid REFERENCES tickets(id) ON DELETE SET NULL,
    work_stream_id  uuid REFERENCES work_streams(id) ON DELETE SET NULL,
    detail          jsonb NOT NULL DEFAULT '{}',
    created_at      timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX planner_actions_turn_idx ON planner_actions (conversation_id, turn);

ALTER TABLE runs ADD COLUMN turn text NOT NULL DEFAULT '';

CREATE TRIGGER planner_conversations_activity AFTER INSERT OR UPDATE OR DELETE ON planner_conversations
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('planner');
CREATE TRIGGER planner_messages_activity AFTER INSERT OR UPDATE OR DELETE ON planner_messages
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('planner');
CREATE TRIGGER planner_actions_activity AFTER INSERT OR UPDATE OR DELETE ON planner_actions
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('planner');
