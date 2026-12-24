package ghsync_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/ghsync"
	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

func (f *fakeWriter) EnsureLabel(_ context.Context, _, _, name, _, _ string) error {
	if f.labelErr != nil {
		return f.labelErr
	}
	f.labelOps = append(f.labelOps, "create "+name)
	return nil
}

func (f *fakeWriter) AddIssueLabel(_ context.Context, _, _ string, _ int, name string) error {
	if f.labelErr != nil {
		return f.labelErr
	}
	f.labelOps = append(f.labelOps, "add "+name)
	return nil
}

func (f *fakeWriter) RemoveIssueLabel(_ context.Context, _, _ string, _ int, name string) error {
	if f.labelErr != nil {
		return f.labelErr
	}
	f.labelOps = append(f.labelOps, "remove "+name)
	return nil
}

// show makes the next read of the project show these labels on the issue.
func (c *commenting) show(labels ...string) {
	c.t.Helper()
	c.fr.mu.Lock()
	defer c.fr.mu.Unlock()
	c.fr.project.Items[0].Labels = labels
}

func (c *commenting) ops() string {
	ops := strings.Join(c.fw.labelOps, ", ")
	c.fw.labelOps = nil
	return ops
}

func labelSetup(t *testing.T, on bool) *commenting {
	c := commentSetup(t, false, "")
	if on {
		c.patch(`{"github":{"statusLabel":true}}`)
	}
	return c
}

func TestNothingIsLabelledWhileTheSwitchIsOff(t *testing.T) {
	c := labelSetup(t, false)
	c.start(cmdPhase)
	c.run()
	pass(t, c.svc)
	if ops := c.ops(); ops != "" {
		t.Fatalf("wrote: %s", ops)
	}
}

func TestEachStepSetsItsLabelAndRemovesThePreviousOne(t *testing.T) {
	c := labelSetup(t, true)
	ctx := context.Background()
	c.start(cmdPhase, approval)
	// The workflow has started and the step waits for a worker.
	pass(t, c.svc)
	if got := c.ops(); got != "create daftpunk:waiting, add daftpunk:waiting" {
		t.Fatalf("ready: %s", got)
	}
	c.show("bug", "daftpunk:waiting")
	pass(t, c.svc)
	if got := c.ops(); got != "" {
		t.Fatalf("wrote without a difference: %s", got)
	}

	a := c.run()
	pass(t, c.svc)
	if got := c.ops(); got != "create daftpunk:running, add daftpunk:running, remove daftpunk:waiting" {
		t.Fatalf("running: %s", got)
	}

	c.show("bug", "daftpunk:running")
	if err := c.app.Engine.Succeed(ctx, c.id, a, map[string]any{}, tickets.SourceDispatcher); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if got := c.ops(); got != "create daftpunk:needs-approval, add daftpunk:needs-approval, remove daftpunk:running" {
		t.Fatalf("approval: %s", got)
	}

	c.show("daftpunk:needs-approval")
	if err := c.app.Engine.Approve(ctx, c.id, c.attempt()); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if got := c.ops(); got != "remove daftpunk:needs-approval" {
		t.Fatalf("finished: %s", got)
	}
	// Labels that are not daftpunk's are never part of what is written.
	var labels []string
	if err := c.app.Pool.QueryRow(ctx, `SELECT labels FROM tickets WHERE id::text = $1`, c.id).Scan(&labels); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(labels, "daftpunk:needs-approval") {
		t.Fatalf("a status label was read as the ticket's label: %v", labels)
	}
}

func TestFailedAndQuestionLabels(t *testing.T) {
	c := labelSetup(t, true)
	ctx := context.Background()
	c.start(cmdPhase)
	a := c.run()
	if err := c.app.Engine.FailWith(ctx, c.id, a, "boom", workflow.Failure{Kind: "exit", Code: 2}, tickets.SourceDispatcher); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if got := c.ops(); got != "create daftpunk:failed, add daftpunk:failed" {
		t.Fatalf("failed: %s", got)
	}

	q := labelSetup(t, true)
	q.start(agentPhase)
	qa := q.run()
	if _, err := q.app.Pool.Exec(ctx, `INSERT INTO escalations (ticket_id, attempt_id, phase_key, question)
		VALUES ($1::uuid, $2::uuid, 'work', 'which one?')`, q.id, qa); err != nil {
		t.Fatal(err)
	}
	if _, err := q.app.Pool.Exec(ctx, `UPDATE tickets SET phase_status = 'blocked' WHERE id::text = $1`, q.id); err != nil {
		t.Fatal(err)
	}
	pass(t, q.svc)
	if got := q.ops(); got != "create daftpunk:question, add daftpunk:question" {
		t.Fatalf("question: %s", got)
	}
}

func TestACancelledWorkflowLosesItsLabelAfterARestart(t *testing.T) {
	c := labelSetup(t, true)
	c.start(cmdPhase)
	pass(t, c.svc)
	c.ops()
	c.show("daftpunk:waiting", "bug")
	if err := c.app.Engine.Close(context.Background(), c.id, "completed"); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if got := c.ops(); got != "remove daftpunk:waiting" {
		t.Fatalf("cancelled: %s", got)
	}
}

func TestAFailedLabelWriteIsRecordedOnceAndRetried(t *testing.T) {
	c := labelSetup(t, true)
	c.start(cmdPhase)
	c.fw.labelErr = errors.New("connection dropped")
	pass(t, c.svc)
	pass(t, c.svc)
	var n int
	if err := c.app.Pool.QueryRow(context.Background(), `SELECT count(*) FROM ticket_events WHERE ticket_id::text = $1
		AND kind = 'issue_label_failed'`, c.id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("events %d %v", n, err)
	}
	c.fw.labelErr = nil
	pass(t, c.svc)
	if got := c.ops(); got != "create daftpunk:waiting, add daftpunk:waiting" {
		t.Fatalf("retry: %s", got)
	}
}

func TestARefusedLabelWriteIsNotRetried(t *testing.T) {
	c := labelSetup(t, true)
	c.start(cmdPhase)
	c.fw.labelErr = &ghcli.Error{Status: 403}
	pass(t, c.svc)
	c.fw.labelErr = nil
	pass(t, c.svc)
	if got := c.ops(); got != "" {
		t.Fatalf("retried: %s", got)
	}
}

func TestLabelRulesCannotUseADaftpunkLabel(t *testing.T) {
	c := labelSetup(t, false)
	var project string
	if err := c.app.Pool.QueryRow(context.Background(), `SELECT project_id::text FROM tickets WHERE id::text = $1`, c.id).Scan(&project); err != nil {
		t.Fatal(err)
	}
	rules := []ghsync.LabelRule{{Label: "Daftpunk:Running", WorkflowID: "x"}}
	if _, err := c.svc.UpdateProject(context.Background(), project, ghsync.ProjectPatch{LabelRules: &rules}); err == nil || !strings.Contains(err.Error(), "daftpunk") {
		t.Fatalf("want a refusal, got %v", err)
	}
}
