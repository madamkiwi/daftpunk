package workflow_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

type env struct {
	t       *testing.T
	app     *startup.App
	e       *workflow.Engine
	project string
}

func setup(t *testing.T) *env {
	t.Helper()
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	en := &env{t: t, app: app, e: app.Engine}
	en.row(`INSERT INTO projects (github_id, owner, number, title) VALUES ('PVT_1', 'acme', 1, 'Roadmap') RETURNING id::text`, &en.project)
	return en
}

func (en *env) row(sql string, dest any, args ...any) {
	en.t.Helper()
	if err := en.app.Pool.QueryRow(context.Background(), sql, args...).Scan(dest); err != nil {
		en.t.Fatalf("%s: %v", sql, err)
	}
}

func (en *env) exec(sql string, args ...any) {
	en.t.Helper()
	if _, err := en.app.Pool.Exec(context.Background(), sql, args...); err != nil {
		en.t.Fatalf("%s: %v", sql, err)
	}
}

func (en *env) ticket(number int, kind string) string {
	en.t.Helper()
	var id string
	en.row(`INSERT INTO tickets (project_id, item_id, kind, repo_owner, repo_name, issue_number, title, issue_state)
		VALUES ($1::uuid, $2, $3, 'acme', 'widgets', $4, 'Ticket', 'open') RETURNING id::text`, &id,
		en.project, "item"+itoa(number), kind, number)
	return id
}

func itoa(n int) string { return strconv.Itoa(n) }

func (en *env) workflowID(name string) string {
	en.t.Helper()
	var id string
	en.row(`SELECT id::text FROM workflows WHERE name = $1`, &id, name)
	return id
}

type state struct {
	State, WF, Phase, PhaseStatus, Attempt, Reason string
}

func (en *env) state(id string) state {
	en.t.Helper()
	var s state
	var attempt *string
	if err := en.app.Pool.QueryRow(context.Background(), `SELECT state, workflow_status, current_phase, phase_status,
		phase_attempt_id::text, blocked_reason FROM tickets WHERE id::text = $1`, id).
		Scan(&s.State, &s.WF, &s.Phase, &s.PhaseStatus, &attempt, &s.Reason); err != nil {
		en.t.Fatal(err)
	}
	if attempt != nil {
		s.Attempt = *attempt
	}
	return s
}

func (en *env) events(id, kind string) int {
	en.t.Helper()
	var n int
	en.row(`SELECT count(*) FROM ticket_events WHERE ticket_id::text = $1 AND kind = $2`, &n, id, kind)
	return n
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func refused(t *testing.T, err error, contains string) {
	t.Helper()
	if !errors.Is(err, tickets.ErrRefused) {
		t.Fatalf("expected a refusal containing %q, got %v", contains, err)
	}
	if !strings.Contains(err.Error(), contains) {
		t.Fatalf("refusal %q does not say %q", err.Error(), contains)
	}
}

// run takes the current agent or action phase through begin and succeed.
func (en *env) run(id string) {
	en.t.Helper()
	ctx := context.Background()
	a := en.state(id).Attempt
	must(en.t, en.e.Begin(ctx, id, a, tickets.SourceDispatcher))
	must(en.t, en.e.Succeed(ctx, id, a, map[string]any{"note": "done"}, tickets.SourceDispatcher))
}

func TestTemplatesAreValidAndSeededOnce(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	list, err := en.app.Workflows.List(ctx, false)
	must(t, err)
	names := map[string]bool{}
	for _, w := range list {
		if w.Builtin {
			names[w.Name] = true
		}
	}
	for _, want := range []string{"Implement", "Standard", "Fast Track", "Full Pipeline", "Subticket", "Triage", "Generic Task"} {
		if !names[want] {
			t.Errorf("template %q is missing", want)
		}
	}
	must(t, en.app.Workflows.Seed(ctx))
	var versions int
	en.row(`SELECT count(*) FROM workflow_versions`, &versions)
	if versions != len(workflow.Templates) {
		t.Fatalf("seeding again added versions: %d", versions)
	}
	if _, err := en.app.Workflows.Update(ctx, en.workflowID("Implement"), workflow.Input{}); !errors.Is(err, workflow.ErrBuiltin) {
		t.Fatalf("a template cannot be edited: %v", err)
	}
}

func TestImplementWorkflowEndToEnd(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	id := en.ticket(1, "issue")
	must(t, en.e.Attach(ctx, id, en.workflowID("Implement"), tickets.SourceOperator))
	if s := en.state(id); s.WF != "attached" || s.Phase != "" {
		t.Fatalf("attached, not started: %+v", s)
	}
	must(t, en.e.Start(ctx, id, tickets.SourceOperator))
	if s := en.state(id); s.Phase != "plan" || s.PhaseStatus != "ready" || s.State != "planning" {
		t.Fatalf("plan is ready: %+v", s)
	}
	en.run(id)
	if s := en.state(id); s.Phase != "implement" || s.State != "executing" {
		t.Fatalf("implement is next: %+v", s)
	}
	en.run(id)
	s := en.state(id)
	if s.Phase != "ci" || s.PhaseStatus != "blocked" || s.State != "awaiting_validation" || !strings.Contains(s.Reason, "GitHub checks") {
		t.Fatalf("the CI gate waits: %+v", s)
	}

	// CI fails: it loops back to implement up to three times, then waits for the operator.
	for i := 1; i <= 3; i++ {
		must(t, en.e.Fail(ctx, id, en.state(id).Attempt, "checks failed", tickets.SourceDispatcher))
		if s := en.state(id); s.Phase != "implement" || s.PhaseStatus != "ready" {
			t.Fatalf("failure %d loops back to implement: %+v", i, s)
		}
		en.run(id)
	}
	must(t, en.e.Fail(ctx, id, en.state(id).Attempt, "checks failed again", tickets.SourceDispatcher))
	if s := en.state(id); s.Phase != "ci" || s.PhaseStatus != "failed" {
		t.Fatalf("past the limit the phase fails and waits: %+v", s)
	}
	must(t, en.e.Retry(ctx, id, en.state(id).Attempt))
	if s := en.state(id); s.Phase != "ci" || s.PhaseStatus != "blocked" {
		t.Fatalf("a retry starts the gate again: %+v", s)
	}
	must(t, en.e.Succeed(ctx, id, en.state(id).Attempt, nil, tickets.SourceDispatcher))
	if s := en.state(id); s.Phase != "merge" || s.State != "validated" {
		t.Fatalf("merge runs on a validated ticket: %+v", s)
	}
	en.run(id)
	if s := en.state(id); s.WF != "finished" || s.State != "closed" {
		t.Fatalf("finishing closes the ticket: %+v", s)
	}
	if n := en.events(id, "closed"); n != 1 {
		t.Fatalf("one closed event, got %d", n)
	}
	var outputs string
	en.row(`SELECT outputs::text FROM tickets WHERE id::text = $1`, &outputs, id)
	if !strings.Contains(outputs, `"plan"`) || !strings.Contains(outputs, `"merge"`) {
		t.Fatalf("phase outputs are kept by phase: %s", outputs)
	}
}

func TestStepsAreSafeToRepeat(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	id := en.ticket(1, "issue")
	must(t, en.e.Attach(ctx, id, en.workflowID("Fast Track"), tickets.SourceOperator))
	must(t, en.e.Start(ctx, id, tickets.SourceOperator))
	must(t, en.e.Start(ctx, id, tickets.SourceOperator)) // a second start is a no-op
	first := en.state(id).Attempt
	must(t, en.e.Begin(ctx, id, first, tickets.SourceDispatcher))
	refused(t, en.e.Begin(ctx, id, first, tickets.SourceDispatcher), "already running")
	must(t, en.e.Succeed(ctx, id, first, nil, tickets.SourceDispatcher))
	must(t, en.e.Succeed(ctx, id, first, nil, tickets.SourceDispatcher)) // repeated: no-op
	if n := en.events(id, "phase_succeeded"); n != 1 {
		t.Fatalf("a repeated success advanced twice: %d", n)
	}
	refused(t, en.e.Fail(ctx, id, first, "late", tickets.SourceDispatcher), "no longer current")
	if s := en.state(id); s.Phase != "ci" {
		t.Fatalf("a stale failure changed nothing: %+v", s)
	}
}

// Design rule R3: every path that starts work uses the one dependency check, and a dependency not
// confirmed closed counts as open.
func TestDependenciesBlockStartAndWorkers(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	blocker := en.ticket(1, "issue")
	id := en.ticket(2, "issue")
	en.exec(`INSERT INTO ticket_dependencies (ticket_id, blocker_owner, blocker_repo, blocker_number, blocker_state, blocker_ticket_id)
		VALUES ($1::uuid, 'acme', 'widgets', 1, 'open', $2::uuid)`, id, blocker)
	en.exec(`INSERT INTO ticket_dependencies (ticket_id, blocker_owner, blocker_repo, blocker_number, blocker_state)
		VALUES ($1::uuid, 'acme', 'other', 9, '')`, id)
	must(t, en.e.Attach(ctx, id, en.workflowID("Fast Track"), tickets.SourceOperator))

	err := en.e.Start(ctx, id, tickets.SourceOperator)
	refused(t, err, "acme/widgets#1 (its ticket is draft)")
	refused(t, err, "acme/other#9 (its state is unknown)")

	must(t, en.e.Close(ctx, blocker, "completed"))
	en.exec(`UPDATE ticket_dependencies SET blocker_state = 'closed' WHERE blocker_repo = 'other'`)
	must(t, en.e.Start(ctx, id, tickets.SourceOperator))

	// The blocker reopens before a worker claims the phase: the worker is not started.
	must(t, en.e.Reopen(ctx, blocker))
	refused(t, en.e.Begin(ctx, id, en.state(id).Attempt, tickets.SourceDispatcher), "waiting on acme/widgets#1")
}

// Design rule R7: approvals are refused for steps that have not started, and an approval belongs
// to one attempt.
func TestApprovalsOnlyForCurrentStartedSteps(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	blocker := en.ticket(1, "issue")
	id := en.ticket(2, "issue")
	en.exec(`INSERT INTO ticket_dependencies (ticket_id, blocker_owner, blocker_repo, blocker_number, blocker_state, blocker_ticket_id)
		VALUES ($1::uuid, 'acme', 'widgets', 1, 'open', $2::uuid)`, id, blocker)
	must(t, en.e.Attach(ctx, id, en.workflowID("Full Pipeline"), tickets.SourceOperator))

	// No attempt exists yet; even a made-up one is refused with what the ticket waits for.
	refused(t, en.e.Approve(ctx, id, "00000000-0000-0000-0000-000000000000"), "has not started: it is waiting on acme/widgets#1")

	must(t, en.e.Close(ctx, blocker, "completed"))
	must(t, en.e.Start(ctx, id, tickets.SourceOperator))
	investigate := en.state(id).Attempt
	refused(t, en.e.Approve(ctx, id, investigate), "does not ask for approval")
	en.run(id) // investigate
	en.run(id) // plan
	s := en.state(id)
	if s.Phase != "approve_plan" || s.State != "awaiting_input" || !strings.Contains(s.Reason, "approval") {
		t.Fatalf("the plan waits for approval: %+v", s)
	}
	refused(t, en.e.Succeed(ctx, id, s.Attempt, nil, tickets.SourceDispatcher), "needs the operator's approval")
	refused(t, en.e.Approve(ctx, id, investigate), "no longer current")
	must(t, en.e.Approve(ctx, id, s.Attempt))
	if s2 := en.state(id); s2.Phase != "implement" {
		t.Fatalf("approval advances: %+v", s2)
	}
	refused(t, en.e.Approve(ctx, id, s.Attempt), "no longer current")

	// A workflow in progress blocks a new attach; once it is cancelled by a close and the ticket
	// reopened, a workflow can be attached again.
	refused(t, en.e.Attach(ctx, id, en.workflowID("Implement"), tickets.SourceOperator), "still in progress")
	must(t, en.e.Close(ctx, id, "not_planned"))
	if s := en.state(id); s.WF != "cancelled" {
		t.Fatalf("closing cancels the workflow: %+v", s)
	}
	var cancelled int
	en.row(`SELECT count(*) FROM phase_attempts WHERE ticket_id::text = $1 AND status = 'cancelled'`, &cancelled, id)
	if cancelled != 1 {
		t.Fatalf("the current attempt is cancelled: %d", cancelled)
	}
	refused(t, en.e.Attach(ctx, id, en.workflowID("Implement"), tickets.SourceOperator), "closed")
	must(t, en.e.Reopen(ctx, id))
	must(t, en.e.Attach(ctx, id, en.workflowID("Implement"), tickets.SourceOperator))
}

// Design rule R6: every route to closed emits the same closed event, exactly once.
func TestEveryRouteToClosedEmitsOneClosedEvent(t *testing.T) {
	en := setup(t)
	ctx := context.Background()

	direct := en.ticket(1, "issue")
	must(t, en.e.Close(ctx, direct, "completed"))
	must(t, en.e.Close(ctx, direct, "completed")) // already closed: no second event

	finished := en.ticket(2, "issue")
	must(t, en.e.Attach(ctx, finished, en.workflowID("Generic Task"), tickets.SourceOperator))
	must(t, en.e.Start(ctx, finished, tickets.SourceOperator))
	en.run(finished)

	fromGitHub := en.ticket(3, "issue")
	tx, err := en.app.Pool.Begin(ctx)
	must(t, err)
	_, err = tickets.Transition(ctx, tx, fromGitHub, "closed", tickets.SourceGitHub, map[string]any{"issueState": "closed"})
	must(t, err)
	must(t, tx.Commit(ctx))

	for name, id := range map[string]string{"direct": direct, "finished workflow": finished, "GitHub": fromGitHub} {
		if n := en.events(id, "closed"); n != 1 {
			t.Errorf("%s close: %d closed events", name, n)
		}
		if s := en.state(id); s.State != "closed" {
			t.Errorf("%s close: state %s", name, s.State)
		}
	}
}

func TestMachineGuards(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	draftItem := en.ticket(1, "draft")
	refused(t, en.e.Attach(ctx, draftItem, en.workflowID("Implement"), tickets.SourceOperator), "draft item")

	id := en.ticket(2, "issue")
	must(t, en.e.Close(ctx, id, "completed"))
	tx, err := en.app.Pool.Begin(ctx)
	must(t, err)
	_, err = tickets.Transition(ctx, tx, id, "executing", tickets.SourceWorkflow, nil)
	_ = tx.Rollback(ctx)
	refused(t, err, "reopened only by GitHub or the operator")
	refused(t, en.e.Close(ctx, id, "because"), "reason must be")

	must(t, en.e.Reopen(ctx, id))
	if s := en.state(id); s.State != "draft" || en.events(id, "reopened") != 1 {
		t.Fatalf("reopen: %+v", s)
	}
	refused(t, en.e.Reopen(ctx, id), "not closed")
}

func TestWorkflowValidationAndVersions(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	bad := []workflow.Phase{
		{Key: "a", Name: "A", Type: "agent", TaskType: "dancer"},
		{Key: "a", Name: "", Type: "gate"},
		{Key: "b", Name: "B", Type: "action", Action: "merge_pr", OnFailure: &workflow.OnFailure{JumpTo: "zz", MaxIterations: 0}},
	}
	name := "Mine"
	_, err := en.app.Workflows.Create(ctx, workflow.Input{Name: &name, Phases: &bad})
	var inv *workflow.InvalidError
	if !errors.As(err, &inv) || len(inv.Problems) < 5 {
		t.Fatalf("every problem is reported: %v", err)
	}

	good := []workflow.Phase{{Key: "work", Name: "Work", Type: "agent", TaskType: "generic"}}
	w, err := en.app.Workflows.Create(ctx, workflow.Input{Name: &name, Phases: &good})
	must(t, err)
	if _, err := en.app.Workflows.Create(ctx, workflow.Input{Name: &name, Phases: &good}); !errors.Is(err, workflow.ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}

	// A ticket pins version 1; editing the phases adds version 2 and leaves the ticket alone.
	id := en.ticket(1, "issue")
	must(t, en.e.Attach(ctx, id, w.ID, tickets.SourceOperator))
	two := append(good, workflow.Phase{Key: "check", Name: "Check", Type: "gate",
		Conditions: []workflow.Condition{{Type: "human_approval"}}})
	w2, err := en.app.Workflows.Update(ctx, w.ID, workflow.Input{Phases: &two})
	must(t, err)
	if w2.Version != 2 || w2.TicketsPinned != 1 {
		t.Fatalf("new version: %+v", w2)
	}
	// Design rule R2: an update that sends only the description keeps the phases.
	desc := "My workflow"
	w3, err := en.app.Workflows.Update(ctx, w.ID, workflow.Input{Description: &desc})
	must(t, err)
	if w3.Version != 2 || len(w3.Phases) != 2 || w3.Description != desc {
		t.Fatalf("a partial update changed other fields: %+v", w3)
	}
	must(t, en.e.Start(ctx, id, tickets.SourceOperator))
	en.run(id)
	if s := en.state(id); s.WF != "finished" {
		t.Fatalf("the ticket ran its pinned one-phase version: %+v", s)
	}
}

func TestFailureJumpsBackOnlyForNamedExitCodes(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	name := "Import"
	phases := []workflow.Phase{
		{Key: "dry", Name: "Dry run", Type: "action", Action: "run_command", Command: "dry"},
		{Key: "ok", Name: "Approve", Type: "gate", Conditions: []workflow.Condition{{Type: "human_approval", Prompt: "Look"}}},
		{Key: "import", Name: "Import", Type: "action", Action: "run_command", Command: "imp",
			OnFailure: &workflow.OnFailure{JumpTo: "dry", MaxIterations: 2, ExitCodes: []int{75}}},
	}
	w, err := en.app.Workflows.Create(ctx, workflow.Input{Name: &name, Phases: &phases})
	must(t, err)
	id := en.ticket(1, "issue")
	must(t, en.e.Attach(ctx, id, w.ID, tickets.SourceOperator))
	must(t, en.e.Start(ctx, id, tickets.SourceOperator))

	toImport := func() (gate string) {
		en.run(id)
		gate = en.state(id).Attempt
		must(t, en.e.Approve(ctx, id, gate))
		must(t, en.e.Begin(ctx, id, en.state(id).Attempt, tickets.SourceDispatcher))
		return gate
	}
	fail := func(fk workflow.Failure) {
		must(t, en.e.FailWith(ctx, id, en.state(id).Attempt, "failed", fk, tickets.SourceDispatcher))
	}

	oldGate := toImport()
	fail(workflow.Failure{Kind: "exit", Code: 75})
	s := en.state(id)
	if s.Phase != "dry" || s.PhaseStatus != "ready" {
		t.Fatalf("a listed code jumps back: %+v", s)
	}
	en.run(id)
	s = en.state(id)
	if s.Phase != "ok" || s.Attempt == oldGate || !strings.Contains(s.Reason, "Import exited with code 75, so Dry run ran again") {
		t.Fatalf("the gate asks again and says why: %+v", s)
	}
	refused(t, en.e.Approve(ctx, id, oldGate), "no longer current")
	must(t, en.e.Approve(ctx, id, s.Attempt))
	must(t, en.e.Begin(ctx, id, en.state(id).Attempt, tickets.SourceDispatcher))

	// Other codes and other kinds of failure wait.
	for _, fk := range []workflow.Failure{{Kind: "exit", Code: 1}, {Kind: "timeout"}, {Kind: "lease_lost"}, {Kind: "server_stopped"}, {}} {
		en2 := en.ticket(10+len(fk.Kind), "issue")
		must(t, en.e.Attach(ctx, en2, w.ID, tickets.SourceOperator))
		must(t, en.e.Start(ctx, en2, tickets.SourceOperator))
		en.run(en2)
		must(t, en.e.Approve(ctx, en2, en.state(en2).Attempt))
		a := en.state(en2).Attempt
		must(t, en.e.Begin(ctx, en2, a, tickets.SourceDispatcher))
		must(t, en.e.FailWith(ctx, en2, a, "failed", fk, tickets.SourceDispatcher))
		if s := en.state(en2); s.Phase != "import" || s.PhaseStatus != "failed" {
			t.Fatalf("%+v waits for the operator: %+v", fk, s)
		}
	}

	// Only jumps count: a second jump is allowed, the third failure waits.
	fail(workflow.Failure{Kind: "exit", Code: 75})
	toImport()
	fail(workflow.Failure{Kind: "exit", Code: 75})
	if s := en.state(id); s.Phase != "import" || s.PhaseStatus != "failed" {
		t.Fatalf("after maxIterations jumps the phase waits: %+v", s)
	}
}

func TestExitCodesAreValidated(t *testing.T) {
	ok := workflow.Phase{Key: "a", Name: "A", Type: "action", Action: "run_command", Command: "x",
		OnFailure: &workflow.OnFailure{JumpTo: "a", MaxIterations: 1, ExitCodes: []int{75}}}
	if p := workflow.Validate([]workflow.Phase{ok}); len(p) != 0 {
		t.Fatalf("valid: %v", p)
	}
	for name, codes := range map[string][]int{"zero": {0}, "high": {256}, "dup": {3, 3}, "empty": {}} {
		bad := ok
		bad.OnFailure = &workflow.OnFailure{JumpTo: "a", MaxIterations: 1, ExitCodes: codes}
		if p := workflow.Validate([]workflow.Phase{bad}); len(p) == 0 {
			t.Fatalf("%s is refused", name)
		}
	}
	agent := workflow.Phase{Key: "a", Name: "A", Type: "agent", TaskType: "generic",
		OnFailure: &workflow.OnFailure{JumpTo: "a", MaxIterations: 1, ExitCodes: []int{75}}}
	if p := workflow.Validate([]workflow.Phase{agent}); len(p) == 0 {
		t.Fatal("exitCodes on an agent phase is refused")
	}
}

func TestSkipToSkipsTheGateWithoutApproving(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	name := "Refresh"
	phases := []workflow.Phase{
		{Key: "check", Name: "Check", Type: "action", Action: "run_command", Command: "chk",
			SkipTo: &workflow.SkipTo{ExitCodes: []int{10}, Phase: "finish"}},
		{Key: "ok", Name: "Approve", Type: "gate", Conditions: []workflow.Condition{{Type: "human_approval", Prompt: "Look"}}},
		{Key: "finish", Name: "Finish", Type: "action", Action: "run_command", Command: "fin"},
	}
	w, err := en.app.Workflows.Create(ctx, workflow.Input{Name: &name, Phases: &phases})
	must(t, err)
	id := en.ticket(1, "issue")
	must(t, en.e.Attach(ctx, id, w.ID, tickets.SourceOperator))
	must(t, en.e.Start(ctx, id, tickets.SourceOperator))
	a := en.state(id).Attempt
	must(t, en.e.Begin(ctx, id, a, tickets.SourceDispatcher))
	refused(t, en.e.SkipTo(ctx, id, a, 11, nil, tickets.SourceDispatcher), "does not skip")
	must(t, en.e.SkipTo(ctx, id, a, 10, nil, tickets.SourceDispatcher))
	if s := en.state(id); s.Phase != "finish" {
		t.Fatalf("goes on at the named phase: %+v", s)
	}
	tw, err := en.app.Workflows.ForTicket(ctx, id)
	must(t, err)
	if v := tw.Phases[1]; v.Status != "skipped" || v.ApprovedAt != nil || !strings.Contains(v.SkipReason, "Check exited with code 10") {
		t.Fatalf("the gate shows as skipped: %+v", v)
	}
	var n int
	must(t, en.app.Pool.QueryRow(ctx, `SELECT count(*) FROM ticket_events WHERE ticket_id::text = $1 AND kind = 'phase_skipped'`, id).Scan(&n))
	if n != 1 {
		t.Fatalf("one phase_skipped event, got %d", n)
	}
}

func TestSkipToIsValidated(t *testing.T) {
	cmd := func(key string, sk *workflow.SkipTo, of *workflow.OnFailure) workflow.Phase {
		return workflow.Phase{Key: key, Name: key, Type: "action", Action: "run_command", Command: "x", SkipTo: sk, OnFailure: of}
	}
	gate := workflow.Phase{Key: "g", Name: "G", Type: "gate", Conditions: []workflow.Condition{{Type: "human_approval"}}}
	merge := workflow.Phase{Key: "m", Name: "M", Type: "action", Action: "merge_pr"}
	checks := workflow.Phase{Key: "c", Name: "C", Type: "gate", Conditions: []workflow.Condition{{Type: "github_checks"}}}
	last := cmd("z", nil, nil)
	good := &workflow.SkipTo{ExitCodes: []int{10}, Phase: "z"}
	if p := workflow.Validate([]workflow.Phase{cmd("a", good, nil), gate, last}); len(p) != 0 {
		t.Fatalf("valid: %v", p)
	}
	bad := map[string][]workflow.Phase{
		"unknown":   {cmd("a", &workflow.SkipTo{ExitCodes: []int{10}, Phase: "nope"}, nil), last},
		"backward":  {last, cmd("a", &workflow.SkipTo{ExitCodes: []int{10}, Phase: "z"}, nil)},
		"zero":      {cmd("a", &workflow.SkipTo{ExitCodes: []int{0}, Phase: "z"}, nil), last},
		"high":      {cmd("a", &workflow.SkipTo{ExitCodes: []int{256}, Phase: "z"}, nil), last},
		"empty":     {cmd("a", &workflow.SkipTo{Phase: "z"}, nil), last},
		"onFailure": {cmd("a", good, &workflow.OnFailure{JumpTo: "a", MaxIterations: 1, ExitCodes: []int{10}}), last},
		"merge":     {cmd("a", good, nil), merge, last},
		"checks":    {cmd("a", good, nil), checks, last},
		"agent":     {{Key: "a", Name: "A", Type: "agent", TaskType: "generic", SkipTo: good}, last},
	}
	for name, ps := range bad {
		if p := workflow.Validate(ps); len(p) == 0 {
			t.Errorf("%s is refused", name)
		}
	}
}
