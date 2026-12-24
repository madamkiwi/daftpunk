package ghsync_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/settings"
	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

type commenting struct {
	*closing
	phases []workflow.Phase
}

func commentSetup(t *testing.T, on bool, mention string) *commenting {
	t.Helper()
	c := &commenting{closing: closeSetup(t, false)}
	if on {
		c.patch(`{"github":{"commentStatus":true,"mention":"` + mention + `"}}`)
	}
	return c
}

func (c *commenting) patch(js string) {
	c.t.Helper()
	if _, err := c.app.Settings.Patch(context.Background(), []byte(js)); err != nil {
		c.t.Fatal(err)
	}
}

// start attaches a workflow of the given phases and starts it.
func (c *commenting) start(phases ...workflow.Phase) {
	c.t.Helper()
	ctx := context.Background()
	name := "Flow " + time.Now().Format("150405.000000")
	desc := ""
	w, err := (&workflow.Store{Pool: c.app.Pool}).Create(ctx, workflow.Input{Name: &name, Description: &desc, Phases: &phases})
	if err != nil {
		c.t.Fatal(err)
	}
	if err := c.app.Engine.Attach(ctx, c.id, w.ID, tickets.SourceOperator); err != nil {
		c.t.Fatal(err)
	}
	if err := c.app.Engine.Start(ctx, c.id, tickets.SourceOperator); err != nil {
		c.t.Fatal(err)
	}
}

func (c *commenting) attempt() string {
	c.t.Helper()
	var a string
	if err := c.app.Pool.QueryRow(context.Background(), `SELECT phase_attempt_id::text FROM tickets WHERE id::text = $1`, c.id).Scan(&a); err != nil {
		c.t.Fatal(err)
	}
	return a
}

func (c *commenting) run() string {
	c.t.Helper()
	a := c.attempt()
	if err := c.app.Engine.Begin(context.Background(), c.id, a, tickets.SourceDispatcher); err != nil {
		c.t.Fatal(err)
	}
	return a
}

func (c *commenting) all() string { return strings.Join(c.fw.comments, "\n----\n") }

var (
	cmdPhase   = workflow.Phase{Key: "import", Name: "Import", Type: "action", Action: "run_command", Command: "import"}
	approval   = workflow.Phase{Key: "ok", Name: "Approve it", Type: "gate", Conditions: []workflow.Condition{{Type: "human_approval", Prompt: "Ship the secret plan?"}}}
	agentPhase = workflow.Phase{Key: "work", Name: "Work", Type: "agent", TaskType: "executor"}
)

func TestNothingIsPostedWhileTheSwitchIsOff(t *testing.T) {
	c := commentSetup(t, false, "")
	c.start(cmdPhase)
	a := c.run()
	if err := c.app.Engine.FailWith(context.Background(), c.id, a, "boom", workflow.Failure{Kind: "exit", Code: 2}, tickets.SourceDispatcher); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	c.patch(`{"github":{"commentStatus":true}}`)
	pass(t, c.svc)
	if len(c.fw.comments) != 0 {
		t.Fatalf("posted: %s", c.all())
	}
}

func TestTheStartCommentIsPostedOnceAndMentionsNobody(t *testing.T) {
	c := commentSetup(t, true, "lily-w")
	c.start(approval)
	pass(t, c.svc)
	pass(t, c.svc)
	// One comment for the start and one for the approval, however often the pass runs.
	if len(c.fw.comments) != 2 {
		t.Fatalf("want 2 comments: %s", c.all())
	}
	if strings.Contains(c.fw.comments[0], "@lily-w") || !strings.Contains(c.fw.comments[0], "daftpunk:status:") {
		t.Fatalf("start comment: %s", c.fw.comments[0])
	}
	if strings.Count(c.fw.comments[1], "@lily-w") != 1 || !strings.HasPrefix(c.fw.comments[1], "@lily-w ") {
		t.Fatalf("approval comment: %s", c.fw.comments[1])
	}
	// Posted rows are not posted again after the table forgets them (a restart between the post and
	// the update): the marker is found first.
	if _, err := c.app.Pool.Exec(context.Background(), `UPDATE issue_comments SET state = 'pending'`); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if len(c.fw.comments) != 2 {
		t.Fatalf("posted again: %s", c.all())
	}
}

func TestApprovalPromptsAreShownOnlyInPrivateRepositories(t *testing.T) {
	c := commentSetup(t, true, "")
	c.start(approval)
	pass(t, c.svc)
	if strings.Contains(c.all(), "secret plan") || !strings.Contains(c.fw.comments[1], "An approval is waiting") {
		t.Fatalf("public repository: %s", c.all())
	}
	if strings.Contains(c.all(), "@") {
		t.Fatalf("no mention was set: %s", c.all())
	}

	p := commentSetup(t, true, "")
	p.fw.private = true
	p.start(approval)
	pass(t, p.svc)
	if !strings.Contains(p.fw.comments[1], "Ship the secret plan?") || !strings.Contains(p.fw.comments[1], "Approve it") {
		t.Fatalf("private repository: %s", p.all())
	}
}

func TestQuestions(t *testing.T) {
	c := commentSetup(t, true, "op")
	c.fw.private = true
	c.start(agentPhase)
	a := c.run()
	if err := c.app.Engine.Escalate(context.Background(), c.id, a, "Which branch?", tickets.SourceDispatcher); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if len(c.fw.comments) != 2 || !strings.Contains(c.fw.comments[1], "Which branch?") || !strings.HasPrefix(c.fw.comments[1], "@op ") {
		t.Fatalf("question: %s", c.all())
	}

	// A question answered before its comment was posted adds none.
	d := commentSetup(t, true, "op")
	d.fw.private = true
	d.start(agentPhase)
	pass(t, d.svc)
	a = d.run()
	if err := d.app.Engine.Escalate(context.Background(), d.id, a, "Which branch?", tickets.SourceDispatcher); err != nil {
		t.Fatal(err)
	}
	var esc string
	if err := d.app.Pool.QueryRow(context.Background(), `SELECT id::text FROM escalations WHERE ticket_id::text = $1`, d.id).Scan(&esc); err != nil {
		t.Fatal(err)
	}
	if err := d.app.Engine.Answer(context.Background(), d.id, esc, "main"); err != nil {
		t.Fatal(err)
	}
	pass(t, d.svc)
	if len(d.fw.comments) != 1 {
		t.Fatalf("only the start comment: %s", d.all())
	}
}

func TestAFailureCommentNeverCarriesOutput(t *testing.T) {
	c := commentSetup(t, true, "op")
	c.fw.private = true
	c.start(cmdPhase)
	a := c.run()
	out := "open /Users/lily/secret/file: denied\ntoken ghp_abcdef1234567890 from 10.1.2.3\n@victim please look\n```"
	if err := c.app.Engine.FailWith(context.Background(), c.id, a, `the command "import" failed (exit status 3):`+"\n"+out,
		workflow.Failure{Kind: "exit", Code: 3}, tickets.SourceDispatcher); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	pass(t, c.svc)
	if len(c.fw.comments) != 2 {
		t.Fatalf("want start and failure: %s", c.all())
	}
	body := c.fw.comments[1]
	for _, bad := range []string{"/Users/lily", "ghp_", "10.1.2.3", "@victim", "denied"} {
		if strings.Contains(body, bad) {
			t.Fatalf("%q was posted:\n%s", bad, body)
		}
	}
	if strings.Count(body, "@") != 1 || !strings.HasPrefix(body, "@op ") {
		t.Fatalf("only the setting is mentioned:\n%s", body)
	}
	if !strings.Contains(body, "Import") || !strings.Contains(body, "exited with code 3") || !strings.Contains(body, "Command: import") {
		t.Fatalf("step, command and kind:\n%s", body)
	}
}

func TestAutomaticRetriesAndJumpsAddNoComment(t *testing.T) {
	c := commentSetup(t, true, "op")
	jump := workflow.Phase{Key: "import", Name: "Import", Type: "action", Action: "run_command", Command: "import",
		OnFailure: &workflow.OnFailure{JumpTo: "import", MaxIterations: 1}}
	c.start(jump)
	a := c.run()
	if err := c.app.Engine.Fail(context.Background(), c.id, a, "boom", tickets.SourceDispatcher); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if len(c.fw.comments) != 1 {
		t.Fatalf("a jump must add nothing beyond the start: %s", c.all())
	}
	// Starting the worker again adds nothing either.
	a = c.run()
	if err := c.app.Engine.Requeue(context.Background(), c.id, a, "died", 5); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if len(c.fw.comments) != 1 {
		t.Fatalf("a requeue must add nothing: %s", c.all())
	}
}

func TestCommentsThatGitHubRefusesOrLoses(t *testing.T) {
	c := commentSetup(t, true, "")
	c.fw.commentErr = errors.New("connection reset by peer")
	c.start(cmdPhase)
	pass(t, c.svc)
	c.fw.commentErr = nil
	pass(t, c.svc)
	if len(c.fw.comments) != 0 {
		t.Fatalf("an unknown outcome is not repeated: %s", c.all())
	}
	var state string
	var events int
	ctx := context.Background()
	if err := c.app.Pool.QueryRow(ctx, `SELECT state FROM issue_comments`).Scan(&state); err != nil || state != "unknown" {
		t.Fatalf("state %q %v", state, err)
	}
	if err := c.app.Pool.QueryRow(ctx, `SELECT count(*) FROM ticket_events WHERE ticket_id::text = $1 AND kind = 'issue_comment_failed'`, c.id).Scan(&events); err != nil || events != 1 {
		t.Fatalf("recorded on the ticket once: %d %v", events, err)
	}
	if st, _, _ := c.state(); st != "" {
		t.Fatalf("close state: %s", st)
	}

	// GitHub being unreachable keeps the row for the next pass and notes it once.
	d := commentSetup(t, true, "")
	d.fw.readErr = errors.New("offline")
	d.start(cmdPhase)
	pass(t, d.svc)
	pass(t, d.svc)
	if err := d.app.Pool.QueryRow(ctx, `SELECT count(*) FROM ticket_events WHERE ticket_id::text = $1 AND kind = 'issue_comment_failed'`, d.id).Scan(&events); err != nil || events != 1 {
		t.Fatalf("noted once: %d %v", events, err)
	}
	d.fw.readErr = nil
	pass(t, d.svc)
	if len(d.fw.comments) != 1 {
		t.Fatalf("posted when reachable again: %s", d.all())
	}
}

func TestTheFinishedCommentWorksWithTheNewSwitchOn(t *testing.T) {
	c := commentSetup(t, true, "op")
	c.turnOn()
	c.start(cmdPhase)
	a := c.run()
	if err := c.app.Engine.Succeed(context.Background(), c.id, a, map[string]any{"command": "import", "output": "ok"}, tickets.SourceDispatcher); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if len(c.fw.closed) != 1 || len(c.fw.comments) != 2 {
		t.Fatalf("closed %v: %s", c.fw.closed, c.all())
	}
	if strings.Contains(c.fw.comments[1], "@op") || !strings.Contains(c.fw.comments[1], "finished") {
		t.Fatalf("finished comment: %s", c.fw.comments[1])
	}
}

func TestOnlyALoginCanBeTheMention(t *testing.T) {
	for _, ok := range []string{"", "lily", "a", "Lily-W-9"} {
		if ok != "" && !settings.ValidLogin(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"@lily", "-lily", "lily-", "li--ly", "li ly", "lily\n@x", "a/b", strings.Repeat("a", 40)} {
		if settings.ValidLogin(bad) {
			t.Errorf("%q should be refused", bad)
		}
		c := commentSetup(t, false, "")
		if _, err := c.app.Settings.Patch(context.Background(), []byte(`{"github":{"mention":`+quote(bad)+`}}`)); err == nil {
			t.Errorf("%q was saved", bad)
		}
	}
}

func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}
