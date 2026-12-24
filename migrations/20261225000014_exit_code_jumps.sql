-- A failed step may jump back only for the exit codes it names. jumped marks a failure that did, so
-- maxIterations counts only those. came_back carries why the ticket came back, from the phase it
-- jumped to until the phase that jumped is entered again, so a gate in between can say so.
ALTER TABLE phase_attempts ADD COLUMN jumped boolean NOT NULL DEFAULT false;
ALTER TABLE tickets ADD COLUMN came_back text NOT NULL DEFAULT '';
ALTER TABLE tickets ADD COLUMN came_back_phase text NOT NULL DEFAULT '';
