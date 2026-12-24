-- A running process holds its ticket's queue until it has ended, even if the ticket was closed
-- meanwhile and its attempt cancelled.
ALTER TABLE phase_attempts ADD COLUMN process_running boolean NOT NULL DEFAULT false;
