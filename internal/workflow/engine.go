package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// Engine moves tickets through their pinned workflow. Every step runs in one transaction that
// locks the ticket row, names the phase attempt it acts on, and is safe to repeat: repeating a
// step that already happened is a no-op, and a step for an attempt that is no longer current is
// refused.
//
// Who calls it: the operator through REST (attach, start, approve, retry, close, reopen) and,
// from the next stage, the dispatcher (begin, succeed, fail). Nothing here runs Claude Code.
type Engine struct {
	Pool *pgxpool.Pool
	// CommentStatus tells whether github.commentStatus is on. When it is nil or false, no comment
	// is queued for the issue, so turning it on never comments on earlier events.
	CommentStatus func() bool
}

func refuse(format string, args ...any) error {
	return &tickets.Refusal{Msg: fmt.Sprintf(format, args...)}
}

type ticketRow struct {
	id, state, kind, wfStatus, phase, phaseStatus string
	versionID, attemptID                          *string
	run                                           int
	followed, projectClosed                       bool
}

func lock(ctx context.Context, tx pgx.Tx, id string) (ticketRow, error) {
	var t ticketRow
	err := tx.QueryRow(ctx, `SELECT t.id::text, t.state, t.kind, t.workflow_status, t.current_phase, t.phase_status,
			t.workflow_version_id::text, t.phase_attempt_id::text, t.workflow_run, p.followed, p.closed
		FROM tickets t JOIN projects p ON p.id = t.project_id WHERE t.id::text = $1 FOR UPDATE OF t`, id).
		Scan(&t.id, &t.state, &t.kind, &t.wfStatus, &t.phase, &t.phaseStatus, &t.versionID, &t.attemptID, &t.run,
			&t.followed, &t.projectClosed)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, tickets.ErrNotFound
	}
	return t, err
}

func phasesOf(ctx context.Context, tx pgx.Tx, versionID *string) ([]Phase, error) {
	if versionID == nil {
		return nil, refuse("the ticket has no workflow attached")
	}
	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT phases FROM workflow_versions WHERE id::text = $1`, *versionID).Scan(&raw); err != nil {
		return nil, err
	}
	var phases []Phase
	return phases, json.Unmarshal(raw, &phases)
}

func indexOf(phases []Phase, key string) int {
	for i, p := range phases {
		if p.Key == key {
			return i
		}
	}
	return -1
}

func (e *Engine) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := e.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func describeOpen(open []tickets.OpenDependency) string {
	parts := make([]string, len(open))
	for i, d := range open {
		parts[i] = d.Ref + " (" + d.Reason + ")"
	}
	return strings.Join(parts, ", ")
}

// depsClosed applies the shared dependency check (design rule R3). A failed lookup is an error,
// which stops the step, so work never starts on a dependency not confirmed closed.
func depsClosed(ctx context.Context, tx pgx.Tx, t ticketRow, doing string) error {
	ok, open, err := tickets.DependenciesClosed(ctx, tx, t.id)
	if err != nil {
		return fmt.Errorf("check dependencies: %w", err)
	}
	if !ok {
		return refuse("cannot %s: the ticket is waiting on %s", doing, describeOpen(open))
	}
	return nil
}

// queueFree applies the shared queue check (design rule R3). A failed lookup is an error, which
// stops the step, so two tickets of one queue never run together.
func queueFree(ctx context.Context, tx pgx.Tx, t ticketRow, doing string) error {
	ref, err := tickets.QueueTurn(ctx, tx, t.id)
	if err != nil {
		return err
	}
	if ref != "" {
		return refuse("cannot %s: the queue is held by %s", doing, ref)
	}
	return nil
}

// Attach pins the latest version of a workflow to a ticket. The check and the attach happen in one
// transaction that locks the ticket, so a step cannot start in between (design rule R7). A
// workflow in progress blocks a new attach; one that finished or was cancelled does not, so a
// reopened ticket can get a workflow again.
func (e *Engine) Attach(ctx context.Context, ticketID, workflowID, source string) error {
	return e.attach(ctx, ticketID, workflowID, source, "")
}

// AttachByLabel is Attach for a project's label rule. It also refuses a ticket that has ever had a
// workflow, checked under the same lock, so a rule never re-runs work the operator already saw.
// The label is kept on the ticket so a start refused for an open dependency can be retried.
func (e *Engine) AttachByLabel(ctx context.Context, ticketID, workflowID, label string) error {
	return e.attach(ctx, ticketID, workflowID, tickets.SourceDispatcher, label)
}

func (e *Engine) attach(ctx context.Context, ticketID, workflowID, source, label string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, err := lock(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		if label != "" && (t.versionID != nil || t.kind != "issue") {
			return refuse("a label rule only attaches to an issue that never had a workflow")
		}
		switch {
		case t.kind == "draft":
			return refuse("a draft item has no issue yet, so it cannot have a workflow")
		case t.state == "closed":
			return refuse("the ticket is closed; reopen it first")
		case t.wfStatus == "in_progress":
			return refuse("the ticket's workflow is still in progress")
		}
		var versionID, name string
		var archived bool
		err = tx.QueryRow(ctx, `SELECT v.id::text, w.name, w.archived FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id
			WHERE w.id::text = $1 ORDER BY v.version DESC LIMIT 1`, workflowID).Scan(&versionID, &name, &archived)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if archived {
			return refuse("the workflow %q is archived", name)
		}
		if _, err := tx.Exec(ctx, `UPDATE tickets SET workflow_version_id = $2::uuid, workflow_status = 'attached',
				workflow_run = workflow_run + 1, current_phase = '', phase_status = '', phase_attempt_id = NULL,
				blocked_reason = '', came_back = '', came_back_phase = '', started_at = NULL, attached_by_label = $3, updated_at = now() WHERE id::text = $1`,
			ticketID, versionID, label); err != nil {
			return err
		}
		detail := map[string]any{"workflow": name, "workflowVersionId": versionID}
		if label != "" {
			detail["label"] = label
		}
		return tickets.Record(ctx, tx, ticketID, "workflow_attached", t.state, t.state, source, detail)
	})
}

// Start begins the attached workflow at its first phase. It refuses while any dependency is not
// confirmed closed (design rule R3).
func (e *Engine) Start(ctx context.Context, ticketID, source string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, err := lock(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		switch {
		case t.wfStatus == "in_progress":
			return nil // already started; repeating is a no-op
		case t.wfStatus != "attached":
			return refuse("attach a workflow before starting the ticket")
		case t.state == "closed":
			return refuse("the ticket is closed")
		case !t.followed || t.projectClosed:
			return refuse("the ticket's project is not followed or is closed")
		}
		if err := depsClosed(ctx, tx, t, "start"); err != nil {
			return err
		}
		if err := queueFree(ctx, tx, t, "start"); err != nil {
			return err
		}
		phases, err := phasesOf(ctx, tx, t.versionID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE tickets SET workflow_status = 'in_progress', started_at = now() WHERE id::text = $1`,
			ticketID); err != nil {
			return err
		}
		ev, err := tickets.RecordID(ctx, tx, ticketID, "workflow_started", t.state, t.state, source, nil)
		if err != nil {
			return err
		}
		if err := e.queueComment(ctx, tx, ticketID, ev, "started", "", "", map[string]any{}); err != nil {
			return err
		}
		t.wfStatus = "in_progress"
		return e.enter(ctx, tx, t, phases[0], source)
	})
}

// enter makes a phase current with a new attempt. Agent, action, and external phases become
// ready for the dispatcher. A gate starts blocked: human approval waits for the operator, and the
// other conditions are checked by the dispatcher's reconcile loop.
func (e *Engine) enter(ctx context.Context, tx pgx.Tx, t ticketRow, p Phase, source string) error {
	var attempt int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(attempt), 0) + 1 FROM phase_attempts
		WHERE ticket_id::text = $1 AND run = $2 AND phase_key = $3`, t.id, t.run, p.Key).Scan(&attempt); err != nil {
		return err
	}
	status, reason := "ready", ""
	if p.Type == "gate" {
		status = "blocked"
		var waits []string
		for _, c := range p.Conditions {
			switch c.Type {
			case "human_approval":
				waits = append(waits, "the operator's approval")
			case "github_checks":
				waits = append(waits, "GitHub checks")
			case "webhook":
				waits = append(waits, "an inbound webhook")
			case "http_check":
				waits = append(waits, "an HTTP check")
			}
		}
		reason = "waiting for " + strings.Join(waits, " and ")
	}
	// A ticket that came back carries why, until the phase that jumped is entered again.
	var why, backFrom string
	if err := tx.QueryRow(ctx, `SELECT came_back, came_back_phase FROM tickets WHERE id::text = $1`, t.id).Scan(&why, &backFrom); err != nil {
		return err
	}
	if backFrom == p.Key {
		why = ""
		if _, err := tx.Exec(ctx, `UPDATE tickets SET came_back = '', came_back_phase = '' WHERE id::text = $1`, t.id); err != nil {
			return err
		}
	}
	if why != "" && p.HumanApproval() {
		reason += ". " + why
	}
	var attemptID string
	if err := tx.QueryRow(ctx, `INSERT INTO phase_attempts (ticket_id, run, phase_key, attempt, status)
		VALUES ($1::uuid, $2, $3, $4, $5) RETURNING id::text`, t.id, t.run, p.Key, attempt, status).Scan(&attemptID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET current_phase = $2, phase_status = $3, phase_attempt_id = $4::uuid,
			blocked_reason = $5, updated_at = now() WHERE id::text = $1`, t.id, p.Key, status, attemptID, reason); err != nil {
		return err
	}
	ev, err := tickets.RecordID(ctx, tx, t.id, "phase_started", "", "", source,
		map[string]any{"phase": p.Key, "attempt": attempt, "attemptId": attemptID})
	if err != nil {
		return err
	}
	if prompt, ok := approvalPrompt(p); ok {
		if err := e.queueComment(ctx, tx, t.id, ev, "approval", attemptID, "",
			map[string]any{"step": p.Name, "prompt": prompt, "why": why}); err != nil {
			return err
		}
	}
	_, err = tickets.Transition(ctx, tx, t.id, StateFor(p), tickets.SourceWorkflow, map[string]any{"phase": p.Key})
	return err
}

// advance moves past phase key: to the next phase, or, after the last, finishes the workflow and
// closes the ticket, which emits the same closed event as any other close (design rule R6).
func (e *Engine) advance(ctx context.Context, tx pgx.Tx, t ticketRow, phases []Phase, key, source string) error {
	i := indexOf(phases, key)
	if i < 0 {
		return fmt.Errorf("phase %q is not in the pinned workflow", key)
	}
	if i+1 < len(phases) {
		return e.enter(ctx, tx, t, phases[i+1], source)
	}
	// A pull request closes its own issue when it merges, and commits without one are not delivered
	// yet. Only a workflow with neither asks the GitHub sync to close the issue.
	if _, err := tx.Exec(ctx, `UPDATE tickets t SET workflow_status = 'finished', current_phase = '', phase_status = '',
			phase_attempt_id = NULL, blocked_reason = '', updated_at = now(),
			close_state = CASE WHEN t.kind = 'issue' AND t.pr_number IS NULL AND NOT $2 AND NOT EXISTS (SELECT 1 FROM phase_attempts a
				WHERE a.ticket_id = t.id AND (a.output->>'commitsAhead')::int > 0) THEN 'pending' ELSE '' END
			WHERE t.id::text = $1`, t.id, changesCode(phases)); err != nil {
		return err
	}
	if err := tickets.Record(ctx, tx, t.id, "workflow_finished", t.state, t.state, source, nil); err != nil {
		return err
	}
	_, err := tickets.Transition(ctx, tx, t.id, "closed", tickets.SourceWorkflow, map[string]any{"reason": "workflow finished"})
	return err
}

// changesCode reports whether a workflow has a step that writes code or merges it.
func changesCode(phases []Phase) bool {
	for _, p := range phases {
		if p.TaskType == "executor" || p.Action == "merge_pr" {
			return true
		}
	}
	return false
}

type attemptRow struct {
	id, key, status string
	run             int
	approved        bool
}

func loadAttempt(ctx context.Context, tx pgx.Tx, ticketID, attemptID string) (attemptRow, error) {
	var a attemptRow
	err := tx.QueryRow(ctx, `SELECT id::text, phase_key, status, run, approved_at IS NOT NULL FROM phase_attempts
		WHERE id::text = $1 AND ticket_id::text = $2`, attemptID, ticketID).Scan(&a.id, &a.key, &a.status, &a.run, &a.approved)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, refuse("no such phase attempt on this ticket")
	}
	return a, err
}

// current loads the ticket, its phases, and the named attempt, and checks the attempt is the
// ticket's current one in a workflow that is in progress. done reports that the attempt already
// reached one of the given statuses, so a repeated step can return quietly.
func current(ctx context.Context, tx pgx.Tx, ticketID, attemptID string, doneStatuses ...string) (ticketRow, []Phase, Phase, attemptRow, bool, error) {
	t, err := lock(ctx, tx, ticketID)
	if err != nil {
		return t, nil, Phase{}, attemptRow{}, false, err
	}
	a, err := loadAttempt(ctx, tx, ticketID, attemptID)
	if err != nil {
		return t, nil, Phase{}, a, false, err
	}
	for _, s := range doneStatuses {
		if a.status == s {
			return t, nil, Phase{}, a, true, nil
		}
	}
	if t.attemptID == nil || *t.attemptID != attemptID || t.wfStatus != "in_progress" {
		return t, nil, Phase{}, a, false, refuse("that phase attempt is no longer current")
	}
	phases, err := phasesOf(ctx, tx, t.versionID)
	if err != nil {
		return t, nil, Phase{}, a, false, err
	}
	i := indexOf(phases, a.key)
	if i < 0 {
		return t, nil, Phase{}, a, false, fmt.Errorf("phase %q is not in the pinned workflow", a.key)
	}
	return t, phases, phases[i], a, false, nil
}

// Approve records the operator's approval for a human-approval gate. It is refused for a ticket
// that has not started, with what it is waiting for, and for any attempt that is not current, so
// an early or stale approval can never apply to a later attempt (design rule R7). Approving also
// runs the shared dependency check (design rule R3).
func (e *Engine) Approve(ctx context.Context, ticketID, attemptID string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, err := lock(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		if t.wfStatus == "attached" {
			ok, open, derr := tickets.DependenciesClosed(ctx, tx, ticketID)
			switch {
			case derr != nil:
				return refuse("the ticket has not started, and its dependencies could not be checked")
			case !ok:
				return refuse("the ticket has not started: it is waiting on %s", describeOpen(open))
			default:
				return refuse("the ticket has not started; start it first")
			}
		}
		t, phases, p, a, done, err := current(ctx, tx, ticketID, attemptID)
		if err != nil {
			return err
		}
		_ = done
		if !p.HumanApproval() {
			return refuse("phase %q does not ask for approval", p.Key)
		}
		if a.status != "blocked" {
			return refuse("phase %q is %s, not waiting for approval", p.Key, a.status)
		}
		if a.approved {
			return nil // approving twice is a no-op
		}
		if err := depsClosed(ctx, tx, t, "approve this step"); err != nil {
			return err
		}
		if err := queueFree(ctx, tx, t, "approve this step"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET approved_at = now() WHERE id::text = $1`, attemptID); err != nil {
			return err
		}
		if err := tickets.Record(ctx, tx, ticketID, "phase_approved", "", "", tickets.SourceOperator,
			map[string]any{"phase": p.Key, "attemptId": attemptID}); err != nil {
			return err
		}
		if !p.OnlyHumanApproval() {
			_, err := tx.Exec(ctx, `UPDATE tickets SET blocked_reason = 'approved; waiting for the other conditions' WHERE id::text = $1`, ticketID)
			return err
		}
		return e.succeed(ctx, tx, t, phases, p, attemptID, nil, tickets.SourceOperator)
	})
}

// Begin claims a ready phase for a worker: ready becomes running, by compare-and-swap on the
// attempt. It runs the shared dependency check, since it starts a worker (design rule R3).
func (e *Engine) Begin(ctx context.Context, ticketID, attemptID, source string) error {
	return e.begin(ctx, ticketID, attemptID, source, false)
}

// BeginProcess is Begin for an attempt whose process the dispatcher starts. It also marks the
// attempt's process as running, which holds the ticket's queue until ProcessEnded, even if the
// ticket is closed meanwhile.
func (e *Engine) BeginProcess(ctx context.Context, ticketID, attemptID, source string) error {
	return e.begin(ctx, ticketID, attemptID, source, true)
}

// ProcessEnded clears the mark BeginProcess set.
func (e *Engine) ProcessEnded(ctx context.Context, attemptID string) error {
	_, err := e.Pool.Exec(ctx, `UPDATE phase_attempts SET process_running = false WHERE id::text = $1 AND process_running`, attemptID)
	return err
}

// AttemptLive reports whether the attempt is still the ticket's current one in a workflow that is
// in progress and has not been cancelled.
func (e *Engine) AttemptLive(ctx context.Context, ticketID, attemptID string) (bool, error) {
	var ok bool
	err := e.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tickets t JOIN phase_attempts a ON a.id = t.phase_attempt_id
		WHERE t.id::text = $1 AND a.id::text = $2 AND a.status <> 'cancelled' AND t.workflow_status = 'in_progress')`,
		ticketID, attemptID).Scan(&ok)
	return ok, err
}

func (e *Engine) begin(ctx context.Context, ticketID, attemptID, source string, process bool) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, _, p, a, done, err := current(ctx, tx, ticketID, attemptID, "running")
		if err != nil {
			return err
		}
		if done {
			return refuse("phase attempt is already running")
		}
		if p.Type == "gate" {
			return refuse("a gate is not run by a worker")
		}
		if a.status != "ready" {
			return refuse("phase %q is %s, not ready", p.Key, a.status)
		}
		if err := depsClosed(ctx, tx, t, "start a worker"); err != nil {
			return err
		}
		if err := queueFree(ctx, tx, t, "start a worker"); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE phase_attempts SET status = 'running', started_at = now(), process_running = $2
			WHERE id::text = $1 AND status = 'ready' AND (retry_at IS NULL OR retry_at <= now())`, attemptID, process)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return refuse("phase attempt was claimed by someone else")
		}
		if _, err := tx.Exec(ctx, `UPDATE tickets SET phase_status = 'running', updated_at = now() WHERE id::text = $1`, ticketID); err != nil {
			return err
		}
		return tickets.Record(ctx, tx, ticketID, "phase_running", "", "", source, map[string]any{"phase": p.Key, "attemptId": attemptID})
	})
}

// Succeed finishes the current attempt and advances. Repeating it for an attempt that already
// succeeded is a no-op.
func (e *Engine) Succeed(ctx context.Context, ticketID, attemptID string, output map[string]any, source string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, phases, p, a, done, err := current(ctx, tx, ticketID, attemptID, "succeeded")
		if err != nil || done {
			return err
		}
		if a.status != "ready" && a.status != "running" && a.status != "blocked" {
			return refuse("phase %q is %s", p.Key, a.status)
		}
		if p.HumanApproval() && !a.approved {
			return refuse("phase %q needs the operator's approval", p.Key)
		}
		return e.succeed(ctx, tx, t, phases, p, attemptID, output, source)
	})
}

func (e *Engine) succeed(ctx context.Context, tx pgx.Tx, t ticketRow, phases []Phase, p Phase, attemptID string, output map[string]any, source string) error {
	if err := e.finishAttempt(ctx, tx, t, p, attemptID, output, source); err != nil {
		return err
	}
	return e.advance(ctx, tx, t, phases, p.Key, source)
}

// finishAttempt marks the attempt succeeded and records its output, without moving on.
func (e *Engine) finishAttempt(ctx context.Context, tx pgx.Tx, t ticketRow, p Phase, attemptID string, output map[string]any, source string) error {
	if output == nil {
		output = map[string]any{}
	}
	b, _ := json.Marshal(output)
	if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET status = 'succeeded', output = $2, finished_at = now()
		WHERE id::text = $1`, attemptID, b); err != nil {
		return err
	}
	if len(output) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE tickets SET outputs = outputs || jsonb_build_object($2::text, $3::jsonb) WHERE id::text = $1`,
			t.id, p.Key, b); err != nil {
			return err
		}
	}
	return tickets.Record(ctx, tx, t.id, "phase_succeeded", "", "", source, map[string]any{"phase": p.Key, "attemptId": attemptID})
}

// SkipTo finishes a run_command attempt whose exit code its skipTo names, records the phases in
// between as skipped, and enters the target phase. It never approves a gate. It is refused when
// the pinned phase does not list the code or a merge or GitHub checks phase lies in between; the
// caller then fails the phase as for any other exit code.
func (e *Engine) SkipTo(ctx context.Context, ticketID, attemptID string, code int, output map[string]any, source string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, phases, p, a, done, err := current(ctx, tx, ticketID, attemptID, "succeeded")
		if err != nil || done {
			return err
		}
		if a.status != "ready" && a.status != "running" {
			return refuse("phase %q is %s", p.Key, a.status)
		}
		if p.Type != "action" || p.Action != "run_command" || !p.SkipTo.Skips(Failure{Kind: "exit", Code: code}) {
			return refuse("phase %q does not skip on exit code %d", p.Key, code)
		}
		from, to := indexOf(phases, p.Key), indexOf(phases, p.SkipTo.Phase)
		if to <= from {
			return refuse("phase %q skips to %q, which is not a later phase", p.Key, p.SkipTo.Phase)
		}
		for _, q := range phases[from+1 : to] {
			if q.Unskippable() {
				return refuse("phase %q cannot be skipped", q.Key)
			}
		}
		if output == nil {
			output = map[string]any{}
		}
		output["exitCode"], output["skippedTo"] = code, p.SkipTo.Phase
		if err := e.finishAttempt(ctx, tx, t, p, attemptID, output, source); err != nil {
			return err
		}
		for _, q := range phases[from+1 : to] {
			reason := fmt.Sprintf("%s exited with code %d, so %s was skipped", p.Name, code, q.Name)
			var attempt int
			if err := tx.QueryRow(ctx, `SELECT coalesce(max(attempt), 0) + 1 FROM phase_attempts
				WHERE ticket_id::text = $1 AND run = $2 AND phase_key = $3`, t.id, t.run, q.Key).Scan(&attempt); err != nil {
				return err
			}
			b, _ := json.Marshal(map[string]any{"by": p.Key, "command": p.Command, "exitCode": code, "reason": reason})
			if _, err := tx.Exec(ctx, `INSERT INTO phase_attempts (ticket_id, run, phase_key, attempt, status, output, finished_at)
				VALUES ($1::uuid, $2, $3, $4, 'skipped', $5, now())`, t.id, t.run, q.Key, attempt, b); err != nil {
				return err
			}
			if err := tickets.Record(ctx, tx, t.id, "phase_skipped", "", "", source, map[string]any{
				"phase": q.Key, "by": p.Key, "command": p.Command, "exitCode": code, "to": p.SkipTo.Phase, "reason": reason}); err != nil {
				return err
			}
		}
		return e.enter(ctx, tx, t, phases[to], source)
	})
}

// Fail fails the current attempt. If the phase names a phase to jump to and has failed no more
// than its maximum iterations, that phase starts again with a new attempt; otherwise the phase is
// failed and waits for the operator. Repeating it for an attempt that already failed is a no-op.
func (e *Engine) Fail(ctx context.Context, ticketID, attemptID, reason, source string) error {
	return e.FailWith(ctx, ticketID, attemptID, reason, Failure{}, source)
}

// Failure says how a step failed, for the comment on its issue, which never carries the reason
// because that can hold a command's output. Kind is exit, timeout, server_stopped, or lease_lost;
// empty means the step failed some other way. Code is the exit code for exit.
type Failure struct {
	Kind string
	Code int
}

// FailWith is Fail with the kind of failure.
func (e *Engine) FailWith(ctx context.Context, ticketID, attemptID, reason string, fk Failure, source string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, phases, p, a, done, err := current(ctx, tx, ticketID, attemptID, "failed")
		if err != nil || done {
			return err
		}
		if a.status != "ready" && a.status != "running" && a.status != "blocked" {
			return refuse("phase %q is %s", p.Key, a.status)
		}
		return e.fail(ctx, tx, t, phases, p, attemptID, reason, fk, source, 0)
	})
}

// fail marks the attempt failed, then jumps or waits for the operator. tries, when above one, is
// how many times a command ran; it goes in the comment on the issue.
func (e *Engine) fail(ctx context.Context, tx pgx.Tx, t ticketRow, phases []Phase, p Phase, attemptID, reason string, fk Failure, source string, tries int) error {
	ticketID := t.id
	if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET status = 'failed', error = $2, finished_at = now()
			WHERE id::text = $1`, attemptID, reason); err != nil {
		return err
	}
	var failures int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM phase_attempts WHERE ticket_id::text = $1 AND run = $2
			AND phase_key = $3 AND status = 'failed'`, ticketID, t.run, p.Key).Scan(&failures); err != nil {
		return err
	}
	if f := p.OnFailure; f != nil && f.ExitCodes != nil {
		if f.Jumps(fk) {
			var jumps int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM phase_attempts WHERE ticket_id::text = $1 AND run = $2
				AND phase_key = $3 AND jumped`, ticketID, t.run, p.Key).Scan(&jumps); err != nil {
				return err
			}
			if jumps < f.MaxIterations {
				target := phases[indexOf(phases, f.JumpTo)]
				why := fmt.Sprintf("%s exited with code %d, so %s ran again", p.Name, fk.Code, target.Name)
				if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET jumped = true WHERE id::text = $1`, attemptID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE tickets SET came_back = $2, came_back_phase = $3 WHERE id::text = $1`,
					ticketID, why, p.Key); err != nil {
					return err
				}
				if err := tickets.Record(ctx, tx, ticketID, "phase_jump", "", "", source, map[string]any{"phase": p.Key,
					"to": f.JumpTo, "jump": jumps + 1, "maxIterations": f.MaxIterations, "exitCode": fk.Code,
					"why": why, "reason": reason}); err != nil {
					return err
				}
				return e.enter(ctx, tx, t, target, source)
			}
			reason = fmt.Sprintf("%s (it already went back %d times)", reason, jumps)
			if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET error = $2 WHERE id::text = $1`, attemptID, reason); err != nil {
				return err
			}
		}
	} else if f != nil && failures <= f.MaxIterations {
		if err := tickets.Record(ctx, tx, ticketID, "phase_jump", "", "", source, map[string]any{"phase": p.Key,
			"to": f.JumpTo, "failure": failures, "maxIterations": f.MaxIterations, "reason": reason}); err != nil {
			return err
		}
		return e.enter(ctx, tx, t, phases[indexOf(phases, f.JumpTo)], source)
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET phase_status = 'failed', blocked_reason = $2, updated_at = now()
			WHERE id::text = $1`, ticketID, reason); err != nil {
		return err
	}
	ev, err := tickets.RecordID(ctx, tx, ticketID, "phase_failed", "", "", source,
		map[string]any{"phase": p.Key, "attemptId": attemptID, "reason": reason, "failures": failures})
	if err != nil {
		return err
	}
	return e.queueComment(ctx, tx, ticketID, ev, "failed", attemptID, "", map[string]any{
		"step": p.Name, "command": p.Command, "failure": fk.Kind, "code": fk.Code, "tries": tries})
}

// RewindToChecks fails the current attempt and starts again the nearest continuous integration
// gate before it, for a check that failed after that gate passed. The gate then fails the usual
// way, so its own on-failure jump (and its iteration limit) applies. It refuses when no such gate
// comes before the current phase.
func (e *Engine) RewindToChecks(ctx context.Context, ticketID, attemptID, reason, source string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, phases, p, a, done, err := current(ctx, tx, ticketID, attemptID, "failed")
		if err != nil || done {
			return err
		}
		if a.status != "ready" && a.status != "running" && a.status != "blocked" {
			return refuse("phase %q is %s", p.Key, a.status)
		}
		gate := -1
		for i := indexOf(phases, p.Key) - 1; i >= 0; i-- {
			if phases[i].Type == "gate" && checksGate(phases[i]) {
				gate = i
				break
			}
		}
		if gate < 0 {
			return refuse("no continuous integration gate comes before phase %q", p.Key)
		}
		if _, err := tx.Exec(ctx, `UPDATE phase_attempts SET status = 'failed', error = $2, finished_at = now()
			WHERE id::text = $1`, attemptID, reason); err != nil {
			return err
		}
		if err := tickets.Record(ctx, tx, ticketID, "phase_jump", "", "", source, map[string]any{"phase": p.Key,
			"to": phases[gate].Key, "reason": reason, "rewound": true}); err != nil {
			return err
		}
		return e.enter(ctx, tx, t, phases[gate], source)
	})
}

func checksGate(p Phase) bool {
	for _, c := range p.Conditions {
		if c.Type == "github_checks" {
			return true
		}
	}
	return false
}

// Retry starts a failed phase again with a new attempt. Only the operator retries.
func (e *Engine) Retry(ctx context.Context, ticketID, attemptID string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, _, p, a, _, err := current(ctx, tx, ticketID, attemptID)
		if err != nil {
			return err
		}
		if a.status != "failed" || t.phaseStatus != "failed" {
			return refuse("only a failed phase can be retried")
		}
		if err := tickets.Record(ctx, tx, ticketID, "phase_retried", "", "", tickets.SourceOperator,
			map[string]any{"phase": p.Key, "attemptId": attemptID}); err != nil {
			return err
		}
		return e.enter(ctx, tx, t, p, tickets.SourceOperator)
	})
}

// Close closes a ticket directly. reason is "completed" or "not_planned".
func (e *Engine) Close(ctx context.Context, ticketID, reason string) error {
	if reason != "completed" && reason != "not_planned" {
		return refuse(`reason must be "completed" or "not_planned"`)
	}
	return e.inTx(ctx, func(tx pgx.Tx) error {
		_, err := tickets.Transition(ctx, tx, ticketID, "closed", tickets.SourceOperator, map[string]any{"reason": reason})
		return err
	})
}

// Reopen moves a closed ticket back to draft.
func (e *Engine) Reopen(ctx context.Context, ticketID string) error {
	return e.inTx(ctx, func(tx pgx.Tx) error {
		t, err := lock(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		if t.state != "closed" {
			return refuse("the ticket is not closed")
		}
		_, err = tickets.Transition(ctx, tx, ticketID, "draft", tickets.SourceOperator, nil)
		return err
	})
}
