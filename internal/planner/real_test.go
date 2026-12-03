package planner_test

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/server"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

// TestRealPlanner runs one real planner turn against this repository's own code, read from the
// local checkout. It is skipped unless DAFTPUNK_REAL_CLAUDE=1, because it spends plan usage.
// Nothing is written to GitHub: the tickets it plans stay local.
func TestRealPlanner(t *testing.T) {
	if os.Getenv("DAFTPUNK_REAL_CLAUDE") != "1" {
		t.Skip("set DAFTPUNK_REAL_CLAUDE=1 to run a real planner turn")
	}
	var realPath []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.Clean(dir) != testutil.FakeBin() {
			realPath = append(realPath, dir)
		}
	}
	t.Setenv("PATH", strings.Join(realPath, string(os.PathListSeparator)))
	claude, err := exec.LookPath("claude")
	if err != nil {
		t.Skip("claude is not installed")
	}
	repo := testutil.RepoRoot()

	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	app.Harness.(*harness.Claude).Bin = claude
	app.Git.GitBin = testutil.RealGit(t)
	app.Git.Remote = func(string, string) string { return repo } // the local checkout stands in for GitHub
	srv := httptest.NewServer(server.New(app).Handler())
	t.Cleanup(srv.Close)
	app.Planner.MCPURL = srv.URL + "/mcp"
	ctx := context.Background()

	var project string
	if err := app.Pool.QueryRow(ctx, `INSERT INTO projects (github_id, owner, number, title) VALUES ('REAL', 'madamkiwi', 1, 'daftpunk')
		RETURNING id::text`).Scan(&project); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Pool.Exec(ctx, `INSERT INTO project_repos (project_id, repo_owner, repo_name, issue_count, is_primary)
		VALUES ($1::uuid, 'madamkiwi', 'daftpunk', 1, true)`, project); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Settings.Patch(ctx, []byte(`{"delivery":{"baseBranch":"main"}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Planner.Send(ctx, project, "Plan one small ticket: add a GET /api/v1/version endpoint that returns the server's build version. "+
		"Look at how the existing endpoints are defined first. Create exactly one ticket and no work stream."); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		v, _ := app.Planner.Get(ctx, project)
		if !v.Busy {
			break
		}
		time.Sleep(3 * time.Second)
	}
	v, _ := app.Planner.Get(ctx, project)
	for _, m := range v.Messages {
		t.Logf("%s: %s", m.Role, m.Body)
	}
	for _, r := range v.Runs {
		t.Logf("run %s %s $%.3f turns=%d actions=%d", r.Status, r.Model, r.CostUSD, r.Turns, len(r.Actions))
	}
	var title, objective, criteria, kind string
	err = app.Pool.QueryRow(ctx, `SELECT title, objective, success_criteria, kind FROM tickets WHERE project_id::text = $1`, project).
		Scan(&title, &objective, &criteria, &kind)
	t.Logf("ticket: %q (%s)\n  objective: %s\n  success criteria: %s", title, kind, objective, criteria)
	if err != nil || len(v.Runs) != 1 || len(v.Runs[0].Actions) != 1 {
		t.Fatalf("expected one run that created one ticket: %v", err)
	}
}
