package ghsync_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/ghsync"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

func (f *fakeWriter) HasIssueComment(_ context.Context, _, _ string, _ int, marker string, _ time.Time) (bool, error) {
	if f.readErr != nil {
		return false, f.readErr
	}
	for _, c := range f.comments {
		if strings.Contains(c, marker) {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeWriter) RepoPrivate(context.Context, string, string) (bool, error) { return f.private, nil }

func (f *fakeWriter) CommentOnIssue(_ context.Context, _, _ string, _ int, body string) error {
	if f.commentErr != nil {
		return f.commentErr
	}
	f.comments = append(f.comments, body)
	return nil
}

func (f *fakeWriter) CloseIssue(_ context.Context, _, _ string, number int) error {
	if f.closeErr != nil {
		return f.closeErr
	}
	f.closed = append(f.closed, number)
	return nil
}

type closing struct {
	t   *testing.T
	app *startup.App
	svc *ghsync.Service
	fw  *fakeWriter
	fr  *fakeReader
	id  string
}

func closeSetup(t *testing.T, on bool) *closing {
	t.Helper()
	app, svc, fr := setup(t)
	c := &closing{t: t, app: app, svc: svc, fr: fr, fw: &fakeWriter{}}
	svc.Out = c.fw
	pass(t, svc)
	if on {
		c.turnOn()
	}
	if err := app.Pool.QueryRow(context.Background(), `SELECT id::text FROM tickets WHERE item_id = 'item1'`).Scan(&c.id); err != nil {
		t.Fatal(err)
	}
	return c
}

func (c *closing) turnOn() {
	c.t.Helper()
	if _, err := c.app.Settings.Patch(context.Background(), []byte(`{"github":{"closeIssues":true}}`)); err != nil {
		c.t.Fatal(err)
	}
}

// finish runs a workflow of the given phases to its end; every phase prints output.
func (c *closing) finish(output string, phases ...workflow.Phase) {
	c.t.Helper()
	ctx := context.Background()
	name, desc := "Refresh "+time.Now().Format("150405.000000"), ""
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
	for range phases {
		var attempt string
		if err := c.app.Pool.QueryRow(ctx, `SELECT phase_attempt_id::text FROM tickets WHERE id::text = $1`, c.id).Scan(&attempt); err != nil {
			c.t.Fatal(err)
		}
		if err := c.app.Engine.Begin(ctx, c.id, attempt, tickets.SourceDispatcher); err != nil {
			c.t.Fatal(err)
		}
		if err := c.app.Engine.Succeed(ctx, c.id, attempt, map[string]any{"command": "import", "output": output}, tickets.SourceDispatcher); err != nil {
			c.t.Fatal(err)
		}
	}
}

func (c *closing) state() (closeState, issueState, ticket string) {
	c.t.Helper()
	if err := c.app.Pool.QueryRow(context.Background(), `SELECT close_state, issue_state, state FROM tickets WHERE id::text = $1`, c.id).
		Scan(&closeState, &issueState, &ticket); err != nil {
		c.t.Fatal(err)
	}
	return
}

var command = workflow.Phase{Key: "import", Name: "Import", Type: "action", Action: "run_command", Command: "import"}

func TestAFinishedWorkflowClosesItsIssue(t *testing.T) {
	c := closeSetup(t, true)
	c.finish("Imported 2 rows\n```\n@someone", command)
	if res := pass(t, c.svc); res.Closed != 1 {
		t.Fatalf("pass: %+v", res)
	}
	if len(c.fw.closed) != 1 || c.fw.closed[0] != 1 || len(c.fw.comments) != 1 {
		t.Fatalf("one comment, then closed: %v %v", c.fw.closed, c.fw.comments)
	}
	if !strings.Contains(c.fw.comments[0], "````text\nImported 2 rows\n```\n@someone\n````\n") {
		t.Fatalf("the output stays inside its code block:\n%s", c.fw.comments[0])
	}
	// Reading daftpunk's own close back changes nothing and writes nothing again (design rule R8).
	c.fr.edit(func(p *ghcli.Project) { p.Items[0].State = "CLOSED" })
	pass(t, c.svc)
	if cs, is, st := c.state(); cs != "done" || is != "closed" || st != "closed" {
		t.Fatalf("got %s %s %s", cs, is, st)
	}
	if len(c.fw.closed) != 1 || len(c.fw.comments) != 1 {
		t.Fatalf("written twice: %v %v", c.fw.closed, c.fw.comments)
	}
}

func TestIssuesStayOpenWhileTheSwitchIsOff(t *testing.T) {
	c := closeSetup(t, false)
	c.finish("done", command)
	pass(t, c.svc)
	c.turnOn()
	pass(t, c.svc)
	if len(c.fw.closed)+len(c.fw.comments) != 0 {
		t.Fatal("turning the switch on must not close issues that finished before")
	}
}

func TestAWorkflowThatWritesCodeLeavesItsIssueOpen(t *testing.T) {
	c := closeSetup(t, true)
	c.finish("done", workflow.Phase{Key: "implement", Name: "Implement", Type: "agent", TaskType: "executor"})
	pass(t, c.svc)
	if len(c.fw.closed)+len(c.fw.comments) != 0 {
		t.Fatal("closed the issue of a workflow whose commits have no pull request")
	}
}

func TestClosingAfterAFailure(t *testing.T) {
	c := closeSetup(t, true)
	c.fw.readErr = errors.New("offline")
	c.finish("done", command)
	pass(t, c.svc)
	if cs, _, _ := c.state(); cs != "pending" || len(c.fw.comments) != 0 {
		t.Fatalf("a failed read is tried again: %s", cs)
	}
	c.fw.readErr, c.fw.closeErr = nil, errors.New("connection reset by peer")
	pass(t, c.svc)
	pass(t, c.svc)
	if cs, is, _ := c.state(); cs != "unknown" || is != "open" || len(c.fw.comments) != 1 {
		t.Fatalf("an unknown outcome is not repeated: %s %s %d", cs, is, len(c.fw.comments))
	}
	// Asked again, it finds its comment and only closes.
	c.fw.closeErr = nil
	if _, err := c.app.Pool.Exec(context.Background(), `UPDATE tickets SET close_state = 'pending' WHERE id::text = $1`, c.id); err != nil {
		t.Fatal(err)
	}
	pass(t, c.svc)
	if cs, _, _ := c.state(); cs != "done" || len(c.fw.comments) != 1 || len(c.fw.closed) != 1 {
		t.Fatalf("got %s, %d comments", cs, len(c.fw.comments))
	}
}
