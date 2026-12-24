-- A workflow may name a queue. Tickets whose workflows name the same queue run one at a time
-- within a project. The queue is read live, so it is not versioned.
--
-- A ticket holds its queue while its workflow is in progress (running, ready, waiting for an
-- approval or an answer, or failed), and after it finished until GitHub has closed its issue,
-- unless it is archived or removed from the project.
ALTER TABLE workflows ADD COLUMN queue text NOT NULL DEFAULT '';
