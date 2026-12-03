package dispatch_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/server"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
	"net/http/httptest"
)

// TestRealPublishAndMerge runs the whole delivery path against GitHub: a real Claude Code worker,
// a real push, a real pull request, and a real squash-merge. It writes to GitHub under the
// operator's name, so it runs only when DAFTPUNK_REAL_GITHUB is set to owner/repo#issue and
// DAFTPUNK_REAL_BASE names a throwaway base branch the pull request may merge into.
func TestRealPublishAndMerge(t *testing.T) {
	target, base := os.Getenv("DAFTPUNK_REAL_GITHUB"), os.Getenv("DAFTPUNK_REAL_BASE")
	if target == "" || base == "" || base == "main" || base == "master" {
		t.Skip("set DAFTPUNK_REAL_GITHUB=owner/repo#issue and DAFTPUNK_REAL_BASE=<throwaway branch> to run")
	}
	repoPart, numPart, _ := strings.Cut(target, "#")
	owner, repo, _ := strings.Cut(repoPart, "/")
	issue, _ := strconv.Atoi(numPart)

	var realPath []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.Clean(dir) != testutil.FakeBin() {
			realPath = append(realPath, dir)
		}
	}
	t.Setenv("PATH", strings.Join(realPath, string(os.PathListSeparator)))
	find := func(name string) string {
		p, err := exec.LookPath(name)
		if err != nil {
			t.Skip(name + " is not installed")
		}
		return p
	}
	gh, claude, git := find("gh"), find("claude"), find("git")

	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	app.Harness.(*harness.Claude).Bin = claude
	app.GhCli.Bin = gh
	app.Git.GitBin, app.Git.GhBin = git, gh
	srv := httptest.NewServer(server.New(app).Handler())
	t.Cleanup(srv.Close)
	app.Dispatcher.MCPURL = srv.URL + "/mcp"
	_ = app.Leases.Redis.FlushDB(context.Background()).Err()
	ctx := context.Background()
	if _, err := app.Settings.Patch(ctx, []byte(`{"dispatch":{"publish":true,"merge":true},"delivery":{"baseBranch":"`+base+`"}}`)); err != nil {
		t.Fatal(err)
	}

	var project, id, wf string
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(app.Pool.QueryRow(ctx, `INSERT INTO projects (github_id, owner, number, dispatch_enabled) VALUES ('REAL', $1, 1, true) RETURNING id::text`, owner).Scan(&project))
	must(app.Pool.QueryRow(ctx, `INSERT INTO tickets (project_id, item_id, kind, repo_owner, repo_name, issue_number, title, objective, success_criteria)
		VALUES ($1::uuid, 'real', 'issue', $2, $3, $4, 'daftpunk merge check', 'Add the file merge-check/hello.txt containing exactly: hello from daftpunk',
		'merge-check/hello.txt exists with that one line and is committed on the ticket branch') RETURNING id::text`,
		project, owner, repo, issue).Scan(&id))
	must(app.Pool.QueryRow(ctx, `SELECT id::text FROM workflows WHERE name = 'Fast Track'`).Scan(&wf))
	must(app.Engine.Attach(ctx, id, wf, "operator"))
	must(app.Engine.Start(ctx, id, "operator"))

	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		app.Dispatcher.Reconcile(ctx)
		for {
			if _, running := app.Dispatcher.Status(); len(running) == 0 {
				break
			}
			time.Sleep(2 * time.Second)
		}
		var state, phase, reason string
		must(app.Pool.QueryRow(ctx, `SELECT state, current_phase, blocked_reason FROM tickets WHERE id::text = $1`, id).Scan(&state, &phase, &reason))
		t.Logf("state=%s phase=%s reason=%q", state, phase, reason)
		if state == "closed" {
			break
		}
		var failed bool
		must(app.Pool.QueryRow(ctx, `SELECT phase_status = 'failed' OR state = 'awaiting_input' FROM tickets WHERE id::text = $1`, id).Scan(&failed))
		if failed {
			break
		}
		time.Sleep(5 * time.Second)
	}
	var events, outputs, prURL string
	must(app.Pool.QueryRow(ctx, `SELECT string_agg(kind, ', ' ORDER BY id) FROM ticket_events WHERE ticket_id::text = $1`, id).Scan(&events))
	must(app.Pool.QueryRow(ctx, `SELECT outputs::text, pr_url FROM tickets WHERE id::text = $1`, id).Scan(&outputs, &prURL))
	t.Logf("events: %s", events)
	t.Logf("outputs: %s", outputs)
	t.Logf("pull request: %s", prURL)
	if !strings.Contains(events, "merged") {
		t.Fatal("the pull request was not merged")
	}
}
