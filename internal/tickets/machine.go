// Package tickets holds the guarded state machine every ticket state change passes through, and
// the one dependency check every path that starts work shares.
//
// Who calls Transition: the GitHub sync (a new Status or a closed or reopened issue), the workflow
// engine (entering a phase, finishing a workflow), and the operator (closing or reopening). Each
// change is recorded in ticket_events. Every route to the closed state records the same "closed"
// event (design rule R6), which stage 9's outbound sync turns into closing the GitHub issue.
package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// States are the ticket states in workflow order.
var States = []string{"draft", "planning", "awaiting_input", "executing", "awaiting_validation", "validated", "closed"}

func ValidState(s string) bool {
	for _, v := range States {
		if v == s {
			return true
		}
	}
	return false
}

// Sources of a change, recorded on each event.
const (
	SourceGitHub     = "github"
	SourceOperator   = "operator"
	SourceWorkflow   = "workflow"
	SourceDispatcher = "dispatcher"
)

// DB is what the machine needs from a transaction or a pool.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

var (
	ErrNotFound = errors.New("ticket not found")
	// ErrRefused is a transition the machine does not allow; the message says why.
	ErrRefused = errors.New("transition refused")
)

// Refusal explains a refused transition or engine step.
type Refusal struct{ Msg string }

func (r *Refusal) Error() string { return r.Msg }
func (r *Refusal) Unwrap() error { return ErrRefused }

// Transition moves a ticket to state `to` inside tx, locking the ticket row. It returns false when
// the ticket is already in that state, which is not an error.
//
// The rules:
//   - A closed ticket reopens only from GitHub (the issue was reopened, or its Status moved off a
//     done option) or by the operator. The workflow engine and the dispatcher never reopen.
//   - The workflow engine and the dispatcher never move a draft item (no issue yet) past draft,
//     because it can never be dispatched. Its board position from GitHub, or the operator's
//     mapping correction, still applies.
//   - Closing ends a workflow that is attached or in progress: it is marked cancelled and its
//     current phase attempt with it. A workflow that finished is left as finished.
func Transition(ctx context.Context, tx DB, ticketID, to, source string, detail map[string]any) (bool, error) {
	if !ValidState(to) {
		return false, &Refusal{Msg: fmt.Sprintf("%q is not a ticket state", to)}
	}
	var from, kind, wf string
	var attempt *string
	err := tx.QueryRow(ctx, `SELECT state, kind, workflow_status, phase_attempt_id::text FROM tickets
		WHERE id::text = $1 FOR UPDATE`, ticketID).Scan(&from, &kind, &wf, &attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	if from == to {
		return false, nil
	}
	if from == "closed" && source != SourceGitHub && source != SourceOperator {
		return false, &Refusal{Msg: "a closed ticket is reopened only by GitHub or the operator"}
	}
	if kind == "draft" && (source == SourceWorkflow || source == SourceDispatcher) && to != "draft" && to != "closed" {
		return false, &Refusal{Msg: "a draft item has no issue yet, so it cannot move past draft"}
	}

	if _, err := tx.Exec(ctx, `UPDATE tickets SET state = $2, updated_at = now() WHERE id::text = $1`, ticketID, to); err != nil {
		return false, err
	}
	kindOfEvent := "state_changed"
	switch {
	case to == "closed":
		kindOfEvent = "closed"
		if wf == "attached" || wf == "in_progress" {
			if _, err := tx.Exec(ctx, `UPDATE tickets SET workflow_status = 'cancelled', phase_status = '', blocked_reason = ''
				WHERE id::text = $1`, ticketID); err != nil {
				return false, err
			}
			if attempt != nil {
				if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET status = 'cancelled', finished_at = now()
					WHERE id::text = $1 AND status IN ('ready', 'running', 'blocked')`, *attempt); err != nil {
					return false, err
				}
			}
		}
	case from == "closed":
		kindOfEvent = "reopened"
	}
	if err := Record(ctx, tx, ticketID, kindOfEvent, from, to, source, detail); err != nil {
		return false, err
	}
	return true, nil
}

// Record adds one event to a ticket's history.
func Record(ctx context.Context, tx DB, ticketID, kind, from, to, source string, detail map[string]any) error {
	_, err := RecordID(ctx, tx, ticketID, kind, from, to, source, detail)
	return err
}

// RecordID adds one event to a ticket's history and returns its id.
func RecordID(ctx context.Context, tx DB, ticketID, kind, from, to, source string, detail map[string]any) (int64, error) {
	if detail == nil {
		detail = map[string]any{}
	}
	b, _ := json.Marshal(detail)
	var id int64
	err := tx.QueryRow(ctx, `INSERT INTO ticket_events (ticket_id, kind, from_state, to_state, source, detail)
		VALUES ($1::uuid, $2, $3, $4, $5, $6) RETURNING id`, ticketID, kind, from, to, source, b).Scan(&id)
	return id, err
}

// OpenDependency is a blocking issue not confirmed closed.
type OpenDependency struct {
	Ref    string `json:"ref"` // owner/repo#number
	Reason string `json:"reason"`
}

// DependenciesClosed is the one dependency check every path that starts work uses (design rule
// R3): starting a workflow, the dispatcher claiming a phase, and approving a step. "Closed" means:
//   - when the blocking issue is a ticket here, that ticket's state is closed;
//   - otherwise, the issue's state as GitHub last reported it is closed.
//
// Anything else counts as open, including a blocker whose state is unknown. A failed lookup
// returns an error, and callers must treat that as open too.
func DependenciesClosed(ctx context.Context, db DB, ticketID string) (bool, []OpenDependency, error) {
	rows, err := db.Query(ctx, `SELECT d.blocker_owner || '/' || d.blocker_repo || '#' || d.blocker_number,
			d.blocker_state, b.state
		FROM ticket_dependencies d LEFT JOIN tickets b ON b.id = d.blocker_ticket_id
		WHERE d.ticket_id::text = $1 ORDER BY 1`, ticketID)
	if err != nil {
		return false, nil, err
	}
	defer rows.Close()
	open := []OpenDependency{}
	for rows.Next() {
		var ref, ghState string
		var ticketState *string
		if err := rows.Scan(&ref, &ghState, &ticketState); err != nil {
			return false, nil, err
		}
		switch {
		case ticketState != nil && *ticketState == "closed":
		case ticketState != nil:
			open = append(open, OpenDependency{Ref: ref, Reason: "its ticket is " + *ticketState})
		case ghState == "closed":
		case ghState == "":
			open = append(open, OpenDependency{Ref: ref, Reason: "its state is unknown"})
		default:
			open = append(open, OpenDependency{Ref: ref, Reason: "it is " + ghState + " on GitHub"})
		}
	}
	if err := rows.Err(); err != nil {
		return false, nil, err
	}
	return len(open) == 0, open, nil
}
