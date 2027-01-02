package dispatch_test

import (
	"context"
	"fmt"
	"testing"
)

// labelRule sets the project's one label rule to the named workflow and returns its id.
func (en *env) labelRule(label, workflow string) string {
	en.t.Helper()
	var wf string
	en.row(`SELECT id::text FROM workflows WHERE name = $1`, &wf, workflow)
	en.exec(`UPDATE projects SET label_rules = $2::jsonb WHERE id::text = $1`, en.project,
		fmt.Sprintf(`[{"label": %q, "workflowId": %q}]`, label, wf))
	return wf
}

// issue creates an open issue ticket in the draft state with the given labels.
func (en *env) issue(number int, labels ...string) string {
	en.t.Helper()
	if labels == nil {
		labels = []string{}
	}
	var id string
	en.row(`INSERT INTO tickets (project_id, item_id, kind, repo_owner, repo_name, issue_number, issue_state, title, body, labels)
		VALUES ($1::uuid, $2, 'issue', 'acme', 'widgets', $3, 'open', 'Nightly probes failed', 'See the run.', $4)
		RETURNING id::text`, &id, en.project, fmt.Sprintf("item%d", number), number, labels)
	return id
}

type wfState struct{ Status, Label, Workflow string }

func (en *env) wf(id string) wfState {
	en.t.Helper()
	var s wfState
	if err := en.app.Pool.QueryRow(context.Background(), `SELECT t.workflow_status, t.attached_by_label,
			coalesce((SELECT w.name FROM workflow_versions v JOIN workflows w ON w.id = v.workflow_id WHERE v.id = t.workflow_version_id), '')
		FROM tickets t WHERE t.id::text = $1`, id).Scan(&s.Status, &s.Label, &s.Workflow); err != nil {
		en.t.Fatal(err)
	}
	return s
}

func TestLabelRuleAttachesAndStartsAMatchingIssue(t *testing.T) {
	en := setup(t)
	en.labelRule("daftpunk:implement", "Fast Track")
	id := en.issue(1, "bug", "Daftpunk:Implement") // labels match without regard to case
	en.worker(nil, nil)

	pass := en.dispatch()
	if pass.RuleStarted != 1 {
		t.Fatalf("the rule starts the ticket: %+v", pass)
	}
	if s := en.wf(id); s.Workflow != "Fast Track" || s.Label != "daftpunk:implement" || s.Status != "in_progress" {
		t.Fatalf("workflow attached by the rule and started: %+v", s)
	}
	var event string
	en.row(`SELECT source || ' ' || (detail->>'label') FROM ticket_events WHERE ticket_id::text = $1 AND kind = 'workflow_attached'`,
		&event, id)
	if event != "dispatcher daftpunk:implement" {
		t.Fatalf("the attach is recorded as the dispatcher's, with the label: %q", event)
	}

	// A later pass does nothing more: the ticket already has its workflow.
	if pass := en.dispatch(); pass.RuleStarted != 0 {
		t.Fatalf("a second pass starts nothing: %+v", pass)
	}
}

func TestLabelRuleLeavesOtherTicketsAlone(t *testing.T) {
	en := setup(t)
	en.labelRule("daftpunk:implement", "Fast Track")
	en.worker(nil, nil)

	unlabelled := en.issue(1, "bug")
	inProgress := en.issue(2, "daftpunk:implement")
	en.exec(`UPDATE tickets SET state = 'executing' WHERE id::text = $1`, inProgress)
	closedIssue := en.issue(3, "daftpunk:implement")
	en.exec(`UPDATE tickets SET issue_state = 'closed', state = 'closed' WHERE id::text = $1`, closedIssue)
	removed := en.issue(4, "daftpunk:implement")
	en.exec(`UPDATE tickets SET removed_at = now() WHERE id::text = $1`, removed)
	// A ticket whose workflow finished is the operator's to run again, even with the label.
	finished := en.issue(5, "daftpunk:implement")
	var generic string
	en.row(`SELECT id::text FROM workflows WHERE name = 'Generic Task'`, &generic)
	if err := en.app.Engine.Attach(context.Background(), finished, generic, "operator"); err != nil {
		t.Fatal(err)
	}
	en.exec(`UPDATE tickets SET workflow_status = 'finished' WHERE id::text = $1`, finished)

	if pass := en.dispatch(); pass.RuleStarted != 0 {
		t.Fatalf("no ticket qualifies: %+v", pass)
	}
	for _, id := range []string{unlabelled, inProgress, closedIssue, removed} {
		if s := en.wf(id); s.Status != "none" {
			t.Fatalf("ticket %s was touched: %+v", id, s)
		}
	}
	if s := en.wf(finished); s.Status != "finished" || s.Workflow != "Generic Task" || s.Label != "" {
		t.Fatalf("the finished ticket keeps its workflow: %+v", s)
	}
}

func TestLabelRuleWaitsForDispatchAndForPause(t *testing.T) {
	en := setup(t)
	en.labelRule("daftpunk:implement", "Fast Track")
	id := en.issue(1, "daftpunk:implement")
	en.worker(nil, nil)

	en.exec(`UPDATE projects SET dispatch_enabled = false`)
	if pass := en.dispatch(); pass.RuleStarted != 0 || en.wf(id).Status != "none" {
		t.Fatalf("dispatch off: %+v %+v", pass, en.wf(id))
	}
	en.exec(`UPDATE projects SET dispatch_enabled = true`)
	if _, err := en.app.Settings.Patch(context.Background(), []byte(`{"dispatch":{"paused":true}}`)); err != nil {
		t.Fatal(err)
	}
	if pass := en.dispatch(); pass.RuleStarted != 0 || en.wf(id).Status != "none" {
		t.Fatalf("paused: %+v %+v", pass, en.wf(id))
	}
	if _, err := en.app.Settings.Patch(context.Background(), []byte(`{"dispatch":{"paused":false}}`)); err != nil {
		t.Fatal(err)
	}
	if pass := en.dispatch(); pass.RuleStarted != 1 {
		t.Fatalf("starts once dispatch is on and not paused: %+v", pass)
	}
}

// Design rule R3: a rule-attached ticket waits for its dependencies like any other start, and is
// started on a later pass once they close.
func TestLabelRuleStartWaitsForDependencies(t *testing.T) {
	en := setup(t)
	en.labelRule("daftpunk:implement", "Fast Track")
	id := en.issue(1, "daftpunk:implement")
	en.exec(`INSERT INTO ticket_dependencies (ticket_id, blocker_owner, blocker_repo, blocker_number, blocker_state)
		VALUES ($1::uuid, 'acme', 'widgets', 99, 'open')`, id)
	en.worker(nil, nil)

	if pass := en.dispatch(); pass.RuleStarted != 0 {
		t.Fatalf("an open dependency holds the start: %+v", pass)
	}
	if s := en.wf(id); s.Status != "attached" || s.Label != "daftpunk:implement" {
		t.Fatalf("attached and waiting: %+v", s)
	}
	en.exec(`UPDATE ticket_dependencies SET blocker_state = 'closed' WHERE ticket_id::text = $1`, id)
	if pass := en.dispatch(); pass.RuleStarted != 1 || en.wf(id).Status != "in_progress" {
		t.Fatalf("started once the dependency closed: %+v %+v", pass, en.wf(id))
	}
}

// An operator attach takes the ticket over from the rule, so the rule never starts it.
func TestOperatorAttachClearsTheRuleMark(t *testing.T) {
	en := setup(t)
	en.labelRule("daftpunk:implement", "Fast Track")
	id := en.issue(1, "daftpunk:implement")
	en.exec(`INSERT INTO ticket_dependencies (ticket_id, blocker_owner, blocker_repo, blocker_number, blocker_state)
		VALUES ($1::uuid, 'acme', 'widgets', 99, 'open')`, id)
	en.worker(nil, nil)
	en.dispatch()

	var generic string
	en.row(`SELECT id::text FROM workflows WHERE name = 'Generic Task'`, &generic)
	if err := en.app.Engine.Attach(context.Background(), id, generic, "operator"); err != nil {
		t.Fatal(err)
	}
	en.exec(`UPDATE ticket_dependencies SET blocker_state = 'closed' WHERE ticket_id::text = $1`, id)
	if pass := en.dispatch(); pass.RuleStarted != 0 {
		t.Fatalf("the rule leaves an operator-attached ticket alone: %+v", pass)
	}
	if s := en.wf(id); s.Status != "attached" || s.Label != "" || s.Workflow != "Generic Task" {
		t.Fatalf("the operator's workflow, not started: %+v", s)
	}
}

func TestLabelRuleStartsTheLowestIssueNumberOfAQueueFirst(t *testing.T) {
	en := setup(t)
	wf := en.labelRule("daftpunk:implement", "Fast Track")
	en.exec(`UPDATE workflows SET queue = 'database' WHERE id::text = $1`, wf)
	en.worker(nil, nil)

	// A sync stored the newer issue first.
	newer := en.issue(2, "daftpunk:implement")
	older := en.issue(1, "daftpunk:implement")
	en.exec(`UPDATE tickets SET created_at = now() - interval '1 minute' WHERE id::text = $1`, newer)

	if pass := en.dispatch(); pass.RuleStarted != 1 {
		t.Fatalf("the queue lets one ticket start: %+v", pass)
	}
	if a, b := en.wf(older), en.wf(newer); a.Status != "in_progress" || b.Status != "attached" {
		t.Fatalf("issue 1 starts and issue 2 waits: %+v, %+v", a, b)
	}
}
