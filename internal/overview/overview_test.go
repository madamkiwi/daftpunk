package overview_test

import (
	"context"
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
