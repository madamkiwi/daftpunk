package workflow

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// Requeue handles a worker that stopped without submitting: the running attempt goes back to
// ready for another worker. After maxExits such exits the attempt is escalated instead, so the
// ticket waits for the operator rather than looping.
func (e *Engine) Requeue(ctx context.Context, ticketID, attemptID, why string, maxExits int) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, _, p, a, done, err := current(ctx, tx, ticketID, attemptID, "succeeded", "failed", "blocked", "cancelled")
		if err != nil || done {
			return err // the worker reported back after all, or the attempt moved on
		}
		if a.status != "running" {
			return nil
		}
		var exits int
		if err := tx.QueryRow(ctx, `UPDATE phase_attempts SET exits = exits + 1, run_id = NULL WHERE id::text = $1
			RETURNING exits`, attemptID).Scan(&exits); err != nil {
			return err
		}
		if exits >= maxExits {
			q := fmt.Sprintf("The worker stopped %d times without submitting (last: %s). What should happen next?", exits, why)
			return escalate(ctx, tx, t, p, attemptID, q, tickets.SourceDispatcher)
		}
		if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET status = 'ready', started_at = NULL WHERE id::text = $1`, attemptID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE tickets SET phase_status = 'ready', updated_at = now() WHERE id::text = $1`, ticketID); err != nil {
			return err
		}
		return tickets.Record(ctx, tx, ticketID, "phase_requeued", "", "", tickets.SourceDispatcher,
			map[string]any{"phase": p.Key, "attemptId": attemptID, "exits": exits, "reason": why})
	})
}

// Escalate records a worker's question. The attempt is blocked and the ticket waits for the
// operator's answer.
func (e *Engine) Escalate(ctx context.Context, ticketID, attemptID, question, source string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, _, p, a, done, err := current(ctx, tx, ticketID, attemptID, "blocked")
		if err != nil {
			return err
		}
		if done {
			return refuse("the step is already waiting for an answer")
		}
		if a.status != "running" {
			return refuse("phase %q is %s, not running", p.Key, a.status)
		}
		return escalate(ctx, tx, t, p, attemptID, question, source)
	})
}

func escalate(ctx context.Context, tx pgx.Tx, t ticketRow, p Phase, attemptID, question, source string) error {
	if _, err := tx.Exec(ctx, `INSERT INTO escalations (ticket_id, attempt_id, phase_key, question)
		VALUES ($1::uuid, $2::uuid, $3, $4)`, t.id, attemptID, p.Key, question); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET status = 'blocked', run_id = NULL WHERE id::text = $1`, attemptID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET phase_status = 'blocked', blocked_reason = $2, updated_at = now()
		WHERE id::text = $1`, t.id, "waiting for your answer: "+question); err != nil {
		return err
	}
	if err := tickets.Record(ctx, tx, t.id, "escalated", "", "", source,
		map[string]any{"phase": p.Key, "attemptId": attemptID, "question": question}); err != nil {
		return err
	}
	_, err := tickets.Transition(ctx, tx, t.id, "awaiting_input", source, map[string]any{"phase": p.Key})
	return err
}

// Answer records the operator's answer to an escalation and starts the phase again with a new
// attempt, whose prompt carries every answer so far.
func (e *Engine) Answer(ctx context.Context, ticketID, escalationID, answer string) error {
	if answer == "" {
		return refuse("the answer is empty")
	}
	return e.inTx(ctx, func(tx pgx.Tx) error {
		var attemptID string
		var answered bool
		err := tx.QueryRow(ctx, `SELECT attempt_id::text, answered_at IS NOT NULL FROM escalations
			WHERE id::text = $1 AND ticket_id::text = $2`, escalationID, ticketID).Scan(&attemptID, &answered)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("no such question on this ticket")
		}
		if err != nil {
			return err
		}
		if answered {
			return refuse("that question was already answered")
		}
		t, _, p, a, _, err := current(ctx, tx, ticketID, attemptID)
		if err != nil {
			return err
		}
		if a.status != "blocked" {
			return refuse("phase %q is no longer waiting for an answer", p.Key)
		}
		if _, err := tx.Exec(ctx, `UPDATE escalations SET answer = $2, answered_at = now() WHERE id::text = $1`,
			escalationID, answer); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET status = 'cancelled', finished_at = now() WHERE id::text = $1`,
			attemptID); err != nil {
			return err
		}
		if err := tickets.Record(ctx, tx, ticketID, "answered", "", "", tickets.SourceOperator,
			map[string]any{"phase": p.Key, "escalationId": escalationID}); err != nil {
			return err
		}
		return enter(ctx, tx, t, p, tickets.SourceOperator)
	})
}

// AttachRun records which harness run is working an attempt.
func (e *Engine) AttachRun(ctx context.Context, attemptID, runID string) error {
	_, err := e.Pool.Exec(ctx, `UPDATE phase_attempts SET run_id = $2::uuid WHERE id::text = $1`, attemptID, runID)
	return err
}

// CurrentRunning reports whether attemptID is still the ticket's current attempt and running. The
// tool endpoint calls it on every worker call, so a stale worker is refused.
func (e *Engine) CurrentRunning(ctx context.Context, ticketID, attemptID string) (bool, error) {
	var ok bool
	err := e.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tickets t JOIN phase_attempts a ON a.id = t.phase_attempt_id
		WHERE t.id::text = $1 AND a.id::text = $2 AND a.status = 'running' AND t.workflow_status = 'in_progress')`,
		ticketID, attemptID).Scan(&ok)
	return ok, err
}
