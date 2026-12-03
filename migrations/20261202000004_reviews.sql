-- Code reviews. Keyed by pull request; a review needs no ticket.

CREATE TABLE reviews (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    repo_owner          text NOT NULL,
    repo_name           text NOT NULL,
    pr_number           integer NOT NULL,
    pr_url              text NOT NULL,
    source              text NOT NULL DEFAULT 'manual',
    -- queued: waiting for capacity or a retry deadline. waiting_draft: the pull request is a draft.
    -- needs_attention: a submission to GitHub has an unknown outcome; never retried automatically.
    -- skipped: the pull request was closed.
    status              text NOT NULL CHECK (status IN
                          ('queued', 'waiting_draft', 'running', 'succeeded', 'failed', 'stopped',
                           'needs_attention', 'skipped')),
    dry_run             boolean NOT NULL DEFAULT true,
    priority            boolean NOT NULL DEFAULT false,
    attempts            integer NOT NULL DEFAULT 0,
    -- Retry deadlines live here so they survive a restart.
    next_attempt_at     timestamptz DEFAULT now(),
    pr_title            text NOT NULL DEFAULT '',
    pr_author           text NOT NULL DEFAULT '',
    head_sha            text NOT NULL DEFAULT '',
    summary             text NOT NULL DEFAULT '',
    -- What the agent's findings recommend. Kept apart from what GitHub confirms was published.
    recommended_verdict text NOT NULL DEFAULT '' CHECK (recommended_verdict IN
                          ('', 'APPROVE', 'REQUEST_CHANGES', 'COMMENT')),
    -- none: not reached. withheld: dry run or publishing off. posting: a submission is in flight.
    -- published: GitHub accepted it. rejected: GitHub refused it (nothing posted). unknown: we
    -- cannot tell whether GitHub received it.
    publish_state       text NOT NULL DEFAULT 'none' CHECK (publish_state IN
                          ('none', 'withheld', 'posting', 'published', 'rejected', 'unknown')),
    published_kind      text NOT NULL DEFAULT '' CHECK (published_kind IN ('', 'review', 'comment')),
    published_id        bigint,
    published_state     text NOT NULL DEFAULT '',
    published_url       text NOT NULL DEFAULT '',
    published_commit    text NOT NULL DEFAULT '',
    worker_id           uuid REFERENCES workers(id) ON DELETE SET NULL,
    run_id              uuid REFERENCES runs(id) ON DELETE SET NULL,
    error               text NOT NULL DEFAULT '',
    created_at          timestamptz NOT NULL DEFAULT now(),
    started_at          timestamptz,
    finished_at         timestamptz,
    updated_at          timestamptz NOT NULL DEFAULT now()
);

-- At most one live review per pull request; pasting the same link again returns it.
CREATE UNIQUE INDEX reviews_one_live_per_pr ON reviews (repo_owner, repo_name, pr_number)
    WHERE status IN ('queued', 'waiting_draft', 'running');
CREATE INDEX reviews_queue_idx ON reviews (priority DESC, created_at) WHERE status IN ('queued', 'waiting_draft');
CREATE INDEX reviews_pr_idx ON reviews (repo_owner, repo_name, pr_number, created_at DESC);

CREATE TABLE review_findings (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    review_id    uuid NOT NULL REFERENCES reviews(id) ON DELETE CASCADE,
    position     integer NOT NULL,
    severity     text NOT NULL CHECK (severity IN ('P0', 'P1', 'P2', 'P3')),
    title        text NOT NULL,
    path         text NOT NULL DEFAULT '',
    line         integer NOT NULL DEFAULT 0,
    body         text NOT NULL,
    -- Same path and title on the same pull request: used to avoid posting a finding twice.
    fingerprint  text NOT NULL,
    -- inline: posted as a line comment. body: posted in the review body. withheld: not posted
    -- (dry run, publishing off, or below the posting policy). duplicate: posted by an earlier review.
    disposition  text NOT NULL DEFAULT 'withheld' CHECK (disposition IN ('inline', 'body', 'withheld', 'duplicate')),
    posted       boolean NOT NULL DEFAULT false
);

CREATE INDEX review_findings_review_idx ON review_findings (review_id, position);

-- A manual stop blocks future automatic reviews of that pull request until the operator resumes it.
CREATE TABLE pr_review_blocks (
    repo_owner  text NOT NULL,
    repo_name   text NOT NULL,
    pr_number   integer NOT NULL,
    review_id   uuid REFERENCES reviews(id) ON DELETE SET NULL,
    blocked_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_owner, repo_name, pr_number)
);
