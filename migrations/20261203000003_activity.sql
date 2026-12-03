-- Activity stream. A trigger on each table sends a notification naming a coarse topic. Postgres
-- delivers notifications only when the transaction commits, and folds identical ones raised in
-- the same transaction into one. The payload is the topic name only, never row data.

CREATE FUNCTION daftpunk_notify() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    old_row jsonb;
    new_row jsonb;
    k       text;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        -- Ignore a change that touches only timestamps (any column whose name ends in _at).
        old_row := to_jsonb(OLD);
        new_row := to_jsonb(NEW);
        FOR k IN SELECT jsonb_object_keys(new_row) LOOP
            IF k LIKE '%\_at' THEN
                old_row := old_row - k;
                new_row := new_row - k;
            END IF;
        END LOOP;
        IF old_row = new_row THEN
            RETURN NULL;
        END IF;
    END IF;
    PERFORM pg_notify('daftpunk_activity', TG_ARGV[0]);
    RETURN NULL;
END;
$$;

CREATE TRIGGER reviews_activity AFTER INSERT OR UPDATE OR DELETE ON reviews
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('reviews');
CREATE TRIGGER review_findings_activity AFTER INSERT OR UPDATE OR DELETE ON review_findings
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('reviews');
CREATE TRIGGER pr_review_blocks_activity AFTER INSERT OR UPDATE OR DELETE ON pr_review_blocks
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('reviews');
CREATE TRIGGER runs_activity AFTER INSERT OR UPDATE OR DELETE ON runs
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('runs');
CREATE TRIGGER pr_feedback_activity AFTER INSERT OR UPDATE OR DELETE ON pr_feedback
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('feedback');
CREATE TRIGGER sessions_activity AFTER INSERT OR UPDATE OR DELETE ON sessions
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('sessions');
CREATE TRIGGER session_links_activity AFTER INSERT OR UPDATE OR DELETE ON session_links
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('sessions');
CREATE TRIGGER operator_settings_activity AFTER INSERT OR UPDATE OR DELETE ON operator_settings
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('settings');
CREATE TRIGGER workers_activity AFTER INSERT OR UPDATE OR DELETE ON workers
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('settings');
CREATE TRIGGER prompt_overrides_activity AFTER INSERT OR UPDATE OR DELETE ON prompt_overrides
    FOR EACH ROW EXECUTE FUNCTION daftpunk_notify('settings');
