-- Delivery (stage 8, third part): the ticket's pull request, and what gate and external phase
-- attempts have received or checked.

ALTER TABLE tickets
    -- The ticket's pull request once daftpunk opened or found it (dispatch.publish).
    ADD COLUMN pr_number   integer,
    ADD COLUMN pr_url      text NOT NULL DEFAULT '',
    -- The head commit daftpunk last pushed; merges are pinned to the checked head.
    ADD COLUMN pr_head_sha text NOT NULL DEFAULT '';

ALTER TABLE phase_attempts
    -- What the attempt has received: an inbound webhook, an external callback, poll answers,
    -- conflict resolver runs. Keys are written by daftpunk only.
    ADD COLUMN signals    jsonb NOT NULL DEFAULT '{}',
    -- When a gate or external phase was last checked, so polls respect their interval.
    ADD COLUMN checked_at timestamptz;
