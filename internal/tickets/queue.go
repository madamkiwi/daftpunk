package tickets

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// holderSQL finds the ticket that holds the queue of ticket $1: same project, a workflow naming
// the same queue (without regard to case), not archived or removed, and either in progress or
// finished with its GitHub close not yet confirmed. $2 is true when the asker has already started,
// so that only a holder that started earlier counts.
const holderSQL = `
SELECT coalesce(nullif(h.repo_owner || '/' || h.repo_name, '/') || '#' || h.issue_number::text, h.id::text)
FROM tickets me
JOIN workflow_versions mv ON mv.id = me.workflow_version_id
JOIN workflows mw ON mw.id = mv.workflow_id AND mw.queue <> ''
JOIN tickets h ON h.project_id = me.project_id AND h.id <> me.id
JOIN workflow_versions hv ON hv.id = h.workflow_version_id
JOIN workflows hw ON hw.id = hv.workflow_id AND lower(hw.queue) = lower(mw.queue)
WHERE me.id::text = $1
  AND NOT h.archived AND h.removed_at IS NULL
  AND (h.workflow_status = 'in_progress'
       OR EXISTS (SELECT 1 FROM phase_attempts pa WHERE pa.ticket_id = h.id AND pa.process_running)
       OR (h.workflow_status = 'finished' AND h.close_state IN ('pending', 'unknown', 'rejected') AND h.issue_state = 'open'))
  AND (NOT $2::boolean OR EXISTS (SELECT 1 FROM phase_attempts pa WHERE pa.ticket_id = h.id AND pa.process_running)
       OR (h.started_at, coalesce(h.issue_number, 0)) < (me.started_at, coalesce(me.issue_number, 0)))
ORDER BY h.started_at NULLS LAST, h.issue_number
LIMIT 1`

// QueueTurn applies the shared queue check (design rule R3). It returns the reference of the
// ticket that holds the ticket's queue, or "" when the ticket has no queue or the queue is free.
// It takes a transaction lock per project and queue, after the ticket row lock, so two starts
// cannot both pass.
func QueueTurn(ctx context.Context, tx pgx.Tx, ticketID string) (string, error) {
	var project, queue, status string
	err := tx.QueryRow(ctx, `SELECT t.project_id::text, lower(w.queue), t.workflow_status FROM tickets t
		JOIN workflow_versions v ON v.id = t.workflow_version_id JOIN workflows w ON w.id = v.workflow_id
		WHERE t.id::text = $1`, ticketID).Scan(&project, &queue, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read queue: %w", err)
	}
	if queue == "" {
		return "", nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('daftpunk:queue:' || $1 || ':' || $2, 0))`,
		project, queue); err != nil {
		return "", fmt.Errorf("lock queue: %w", err)
	}
	return holder(ctx, tx, ticketID, status == "in_progress")
}

func holder(ctx context.Context, db DB, ticketID string, started bool) (string, error) {
	var ref string
	err := db.QueryRow(ctx, holderSQL, ticketID, started).Scan(&ref)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("check queue: %w", err)
	}
	return ref, nil
}

// QueueWaitingFor returns the reference of the ticket an attached ticket waits for, or "".
func QueueWaitingFor(ctx context.Context, db DB, ticketID string) (string, error) {
	return holder(ctx, db, ticketID, false)
}
