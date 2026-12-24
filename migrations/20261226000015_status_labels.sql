-- Outbound sync, fourth part: a label on a ticket's issue that shows the step the workflow is at.
-- The labels the sync last saw on the issue are kept apart from tickets.labels, so reading
-- daftpunk's own labels back is never taken as a change to the ticket (design rule R8).
ALTER TABLE tickets
    ADD COLUMN status_labels_seen   text[] NOT NULL DEFAULT '{}',
    -- The label whose write failed and was recorded, so the failure is recorded once.
    ADD COLUMN status_label_failed  text NOT NULL DEFAULT '',
    -- GitHub refused that write, so it is not tried again until the wanted label changes.
    ADD COLUMN status_label_refused boolean NOT NULL DEFAULT false;
