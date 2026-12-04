package overview_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/overview"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

func TestOverviewSortsWork(t *testing.T) {
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := app.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO reviews (repo_owner, repo_name, pr_number, pr_url, status) VALUES
		('acme', 'widgets', 1, 'u1', 'queued'),
		('acme', 'widgets', 2, 'u2', 'running'),
		('acme', 'widgets', 3, 'u3', 'failed'),
		('acme', 'widgets', 4, 'u4', 'succeeded')`)
	// A failure that a later successful review replaced does not need attention.
	exec(`INSERT INTO reviews (repo_owner, repo_name, pr_number, pr_url, status, created_at) VALUES
		('acme', 'widgets', 5, 'u5', 'failed', now() - interval '1 hour'), ('acme', 'widgets', 5, 'u5', 'succeeded', now())`)
	exec(`INSERT INTO runs (kind, subject, status) VALUES ('review', 'u2', 'running'), ('review', 'u4', 'succeeded')`)
	exec(`INSERT INTO pr_feedback (repo_owner, repo_name, pr_number, pr_url, github_review_id, author, state, status) VALUES
		('acme', 'widgets', 9, 'u9', 1, 'bob', 'CHANGES_REQUESTED', 'new'),
		('acme', 'widgets', 9, 'u9', 2, 'carol', 'COMMENTED', 'acknowledged')`)

	o, err := overview.Build(ctx, overview.Deps{Pool: app.Pool, Tracker: app.Tracker, Limiter: app.Limiter,
		Gate: app.Gate, Settings: app.Settings})
	if err != nil {
		t.Fatal(err)
	}
	if len(o.InFlight.Reviews) != 1 || o.InFlight.Reviews[0].PRNumber != 2 || o.Capacity.ReviewsRunning != 1 {
		t.Fatalf("in flight reviews: %+v", o.InFlight.Reviews)
	}
	if len(o.Waiting.Reviews) != 1 || o.Waiting.Reviews[0].PRNumber != 1 {
		t.Fatalf("queued reviews must be waiting, not active: %+v", o.Waiting.Reviews)
	}
	if len(o.NeedsAttention.Reviews) != 1 || o.NeedsAttention.Reviews[0].PRNumber != 3 {
		t.Fatalf("needs attention: %+v", o.NeedsAttention.Reviews)
	}
	if len(o.InFlight.Runs) != 1 || o.InFlight.Runs[0].Attached {
		t.Fatalf("live runs: %+v", o.InFlight.Runs)
	}
	if len(o.NeedsAttention.Feedback) != 1 || o.NeedsAttention.Feedback[0].Author != "bob" {
		t.Fatalf("feedback: %+v", o.NeedsAttention.Feedback)
	}
	if o.InFlight.Tickets == nil || o.NeedsAttention.Gates == nil || o.Usage.Windows == nil {
		t.Fatal("lists for later stages must be empty, not null")
	}
}

func TestOverviewListsTicketPhasesAndApprovals(t *testing.T) {
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	ctx := context.Background()
	var project string
	if err := app.Pool.QueryRow(ctx, `INSERT INTO projects (github_id, owner, number) VALUES ('P', 'acme', 1) RETURNING id::text`).Scan(&project); err != nil {
		t.Fatal(err)
	}
	ticket := func(n int) string {
		var id string
		if err := app.Pool.QueryRow(ctx, `INSERT INTO tickets (project_id, item_id, kind, repo_owner, repo_name, issue_number, title)
			VALUES ($1::uuid, $2, 'issue', 'acme', 'widgets', $3, 'T') RETURNING id::text`, project, fmt.Sprint("i", n), n).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	wf := func(name string) string {
		var id string
		_ = app.Pool.QueryRow(ctx, `SELECT id::text FROM workflows WHERE name = $1`, name).Scan(&id)
		return id
	}
	attempt := func(id string) string {
		var a string
		_ = app.Pool.QueryRow(ctx, `SELECT phase_attempt_id::text FROM tickets WHERE id::text = $1`, id).Scan(&a)
		return a
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	ready := ticket(1)
	must(app.Engine.Attach(ctx, ready, wf("Fast Track"), "operator"))
	must(app.Engine.Start(ctx, ready, "operator"))

	running := ticket(2)
	must(app.Engine.Attach(ctx, running, wf("Fast Track"), "operator"))
	must(app.Engine.Start(ctx, running, "operator"))
	must(app.Engine.Begin(ctx, running, attempt(running), "dispatcher"))

	approval := ticket(3)
	must(app.Engine.Attach(ctx, approval, wf("Triage"), "operator"))
	must(app.Engine.Start(ctx, approval, "operator"))
	a := attempt(approval)
	must(app.Engine.Begin(ctx, approval, a, "dispatcher"))
	must(app.Engine.Succeed(ctx, approval, a, nil, "dispatcher"))

	failed := ticket(4)
	must(app.Engine.Attach(ctx, failed, wf("Generic Task"), "operator"))
	must(app.Engine.Start(ctx, failed, "operator"))
	must(app.Engine.Fail(ctx, failed, attempt(failed), "worker gave up", "dispatcher"))

	// Waiting on a dependency: attached, not started, so never offered for approval (R7).
	blocked := ticket(5)
	must(app.Engine.Attach(ctx, blocked, wf("Triage"), "operator"))
	if _, err := app.Pool.Exec(ctx, `INSERT INTO ticket_dependencies (ticket_id, blocker_owner, blocker_repo, blocker_number, blocker_state)
		VALUES ($1::uuid, 'acme', 'widgets', 99, 'open')`, blocked); err != nil {
		t.Fatal(err)
	}

	o, err := overview.Build(ctx, overview.Deps{Pool: app.Pool, Tracker: app.Tracker, Limiter: app.Limiter, Gate: app.Gate, Settings: app.Settings})
	must(err)
	if len(o.Waiting.Tickets) != 1 || o.Waiting.Tickets[0].ID != ready {
		t.Errorf("a ready phase waits: %+v", o.Waiting.Tickets)
	}
	if len(o.InFlight.Tickets) != 1 || o.InFlight.Tickets[0].ID != running || len(o.InFlight.Phases) != 1 {
		t.Errorf("only a running phase is in flight: %+v", o.InFlight)
	}
	if len(o.NeedsAttention.Gates) != 1 || o.NeedsAttention.Gates[0].TicketID != approval || o.NeedsAttention.Gates[0].Ref != "acme/widgets#3" {
		t.Errorf("one approval is asked for: %+v", o.NeedsAttention.Gates)
	}
	if len(o.NeedsAttention.Tickets) != 1 || o.NeedsAttention.Tickets[0].ID != failed || len(o.NeedsAttention.Phases) != 1 {
		t.Errorf("a failed phase needs attention: %+v", o.NeedsAttention)
	}
}

// A worker's open question reaches the tray with its escalation id, and answering it from there
// clears it and starts the phase again.
func TestOverviewOffersAnswerToOpenQuestion(t *testing.T) {
	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var project, id, wf string
	must(app.Pool.QueryRow(ctx, `INSERT INTO projects (github_id, owner, number) VALUES ('P', 'acme', 1) RETURNING id::text`).Scan(&project))
	must(app.Pool.QueryRow(ctx, `INSERT INTO tickets (project_id, item_id, kind, repo_owner, repo_name, issue_number, title)
		VALUES ($1::uuid, 'i1', 'issue', 'acme', 'widgets', 1, 'T') RETURNING id::text`, project).Scan(&id))
	must(app.Pool.QueryRow(ctx, `SELECT id::text FROM workflows WHERE name = 'Fast Track'`).Scan(&wf))
	must(app.Engine.Attach(ctx, id, wf, "operator"))
	must(app.Engine.Start(ctx, id, "operator"))
	var attempt string
	must(app.Pool.QueryRow(ctx, `SELECT phase_attempt_id::text FROM tickets WHERE id::text = $1`, id).Scan(&attempt))
	must(app.Engine.Begin(ctx, id, attempt, "dispatcher"))
	must(app.Engine.Escalate(ctx, id, attempt, "Which branch?", "dispatcher"))

	deps := overview.Deps{Pool: app.Pool, Tracker: app.Tracker, Limiter: app.Limiter, Gate: app.Gate, Settings: app.Settings}
	o, err := overview.Build(ctx, deps)
	must(err)
	if len(o.NeedsAttention.Tickets) != 1 {
		t.Fatalf("the question needs attention: %+v", o.NeedsAttention)
	}
	it := o.NeedsAttention.Tickets[0]
	if it.EscalationID == "" || it.Question != "Which branch?" {
		t.Fatalf("the item carries the open question: %+v", it)
	}

	must(app.Engine.Answer(ctx, id, it.EscalationID, "main"))
	o, err = overview.Build(ctx, deps)
	must(err)
	if len(o.NeedsAttention.Tickets) != 0 || len(o.Waiting.Tickets) != 1 {
		t.Errorf("answering clears the question and readies the phase: %+v %+v", o.NeedsAttention, o.Waiting)
	}
}
