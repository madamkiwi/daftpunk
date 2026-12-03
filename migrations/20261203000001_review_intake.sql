-- Review intake: the review request poller, the re-review watcher, and the feedback watcher.

-- GitHub timeline events already acted on. Each explicit review request (or re-request) and each
-- dismissal is its own event with its own ID, so a new request queues a new review while the same
-- event never queues twice.
CREATE TABLE review_intake_events (
    event_id    text PRIMARY KEY,
    kind        text NOT NULL CHECK (kind IN ('review_requested', 'review_dismissed')),
    repo_owner  text NOT NULL,
    repo_name   text NOT NULL,
    pr_number   integer NOT NULL,
    -- The review this event queued; empty when it queued nothing (blocked, or a live review existed).
    review_id   uuid REFERENCES reviews(id) ON DELETE SET NULL,
    outcome     text NOT NULL DEFAULT '',
    handled_at  timestamptz NOT NULL DEFAULT now()
);

-- What a watcher last saw of a pull request in search results. A pull request whose updated time
-- has not changed is not read again, which keeps API use low. kind is 'requests' for the request
-- poller and 'feedback' for the feedback watcher.
CREATE TABLE review_intake_seen (
    kind        text NOT NULL CHECK (kind IN ('requests', 'feedback')),
    repo_owner  text NOT NULL,
    repo_name   text NOT NULL,
    pr_number   integer NOT NULL,
    updated_at  text NOT NULL,
    seen_at     timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (kind, repo_owner, repo_name, pr_number)
);

-- The re-review watcher's memory: the newest head seen after the last review, and when it was
-- first seen. A head must stay unchanged for the quiet period before it is reviewed.
CREATE TABLE review_watch (
    repo_owner    text NOT NULL,
    repo_name     text NOT NULL,
    pr_number     integer NOT NULL,
    head_sha      text NOT NULL,
    head_seen_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_owner, repo_name, pr_number)
);

-- Reviews other people left on the operator's own pull requests. Only read from GitHub; nothing is
-- written back. The body is kept short and is untrusted text, shown to the operator only.
CREATE TABLE pr_feedback (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    repo_owner        text NOT NULL,
    repo_name         text NOT NULL,
    pr_number         integer NOT NULL,
    pr_url            text NOT NULL,
    pr_title          text NOT NULL DEFAULT '',
    github_review_id  bigint NOT NULL,
    author            text NOT NULL,
    state             text NOT NULL,
    body              text NOT NULL DEFAULT '',
    url               text NOT NULL DEFAULT '',
    submitted_at      timestamptz,
    -- new: listed under "needs attention". acknowledged: the operator has seen it.
    status            text NOT NULL DEFAULT 'new' CHECK (status IN ('new', 'acknowledged')),
    created_at        timestamptz NOT NULL DEFAULT now(),
    acknowledged_at   timestamptz,
    UNIQUE (repo_owner, repo_name, github_review_id)
);

CREATE INDEX pr_feedback_new_idx ON pr_feedback (created_at DESC) WHERE status = 'new';

-- Pull requests the feedback watcher has looked at before. The first look records reviews older
-- than a week as already acknowledged, so turning the watcher on does not flood the list.
CREATE TABLE pr_feedback_tracked (
    repo_owner     text NOT NULL,
    repo_name      text NOT NULL,
    pr_number      integer NOT NULL,
    first_seen_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_owner, repo_name, pr_number)
);
