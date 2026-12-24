package workflow

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
)

// approvalPrompt returns the prompt of a gate that waits for the operator's approval.
func approvalPrompt(p Phase) (string, bool) {
	if p.Type != "gate" {
		return "", false
	}
	for _, c := range p.Conditions {
		if c.Type == "human_approval" {
			return c.Prompt, true
		}
	}
	return "", false
}

// queueComment queues a comment on the ticket's issue, in the same transaction as the event it
// reports, so a restart neither loses it nor posts it twice (design rule R9). Nothing is queued
// while github.commentStatus is off, or for a ticket without an issue. The GitHub sync posts it.
func (e *Engine) queueComment(ctx context.Context, tx pgx.Tx, ticketID string, eventID int64, kind, attemptID, escalationID string, detail map[string]any) error {
	if e.CommentStatus == nil || !e.CommentStatus() {
		return nil
	}
	b, _ := json.Marshal(detail)
	_, err := tx.Exec(ctx, `INSERT INTO issue_comments (ticket_id, event_id, kind, attempt_id, escalation_id, detail)
		SELECT t.id, $2, $3, nullif($4, '')::uuid, nullif($5, '')::uuid, $6 FROM tickets t
		WHERE t.id::text = $1 AND t.issue_number IS NOT NULL
		ON CONFLICT (event_id) DO NOTHING`, ticketID, eventID, kind, attemptID, escalationID, b)
	return err
}
