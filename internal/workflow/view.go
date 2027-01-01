package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// PhaseView is one phase of a ticket's pinned workflow with its latest attempt in the current run.
type PhaseView struct {
	Phase
	// Status is pending (not reached in this run), or the latest attempt's status.
	Status        string     `json:"status"`
	Attempts      int        `json:"attempts"`
	AttemptID     *string    `json:"attemptId"`
	Error         string     `json:"error"`
	ApprovedAt    *time.Time `json:"approvedAt"`
	Current       bool       `json:"current"`
	ApprovalAsked bool       `json:"approvalAsked"`
	// Output is what a finished run_command phase printed, for the operator to read before approving.
	Output string `json:"output"`
	// SkipReason says why a skipped phase was skipped.
	SkipReason string `json:"skipReason"`
}

// TicketWorkflow is the workflow pinned to a ticket and where the ticket is in it.
type TicketWorkflow struct {
	WorkflowID string      `json:"workflowId"`
	Name       string      `json:"name"`
	Version    int         `json:"version"`
	Phases     []PhaseView `json:"phases"`
}

// ForTicket returns the ticket's pinned workflow, or nil when none is attached.
func (s *Store) ForTicket(ctx context.Context, ticketID string) (*TicketWorkflow, error) {
	var tw TicketWorkflow
	var raw []byte
	var run int
	var currentAttempt *string
	err := s.Pool.QueryRow(ctx, `SELECT w.id::text, w.name, v.version, v.phases, t.workflow_run, t.phase_attempt_id::text
		FROM tickets t JOIN workflow_versions v ON v.id = t.workflow_version_id JOIN workflows w ON w.id = v.workflow_id
		WHERE t.id::text = $1`, ticketID).Scan(&tw.WorkflowID, &tw.Name, &tw.Version, &raw, &run, &currentAttempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var phases []Phase
	if err := json.Unmarshal(raw, &phases); err != nil {
		return nil, err
	}
	type latest struct {
		id, status, errMsg, output, reason string
		approved                           *time.Time
		count                              int
	}
	byKey := map[string]latest{}
	rows, err := s.Pool.Query(ctx, `SELECT DISTINCT ON (phase_key) phase_key, id::text, status, error, coalesce(output->>'output', ''), coalesce(output->>'reason', ''), approved_at,
			count(*) OVER (PARTITION BY phase_key)
		FROM phase_attempts WHERE ticket_id::text = $1 AND run = $2 ORDER BY phase_key, attempt DESC`, ticketID, run)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var k string
		var l latest
		if err := rows.Scan(&k, &l.id, &l.status, &l.errMsg, &l.output, &l.reason, &l.approved, &l.count); err != nil {
			rows.Close()
			return nil, err
		}
		byKey[k] = l
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, p := range phases {
		v := PhaseView{Phase: p, Status: "pending", ApprovalAsked: p.HumanApproval()}
		if l, ok := byKey[p.Key]; ok {
			id := l.id
			v.Status, v.Attempts, v.AttemptID, v.Error, v.ApprovedAt = l.status, l.count, &id, l.errMsg, l.approved
			if p.Action == "run_command" {
				v.Output = l.output
			}
			if l.status == "skipped" {
				v.SkipReason = l.reason
			}
			v.Current = currentAttempt != nil && *currentAttempt == l.id
		}
		tw.Phases = append(tw.Phases, v)
	}
	return &tw, nil
}
