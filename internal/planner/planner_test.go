package planner_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/dispatch"
	"github.com/madamkiwi/daftpunk/internal/planner"
	"github.com/madamkiwi/daftpunk/internal/server"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

type env struct {
	t       *testing.T
	app     *startup.App
	srv     *httptest.Server
	project string
	args    string
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command(testutil.RealGit(t), args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

func setup(t *testing.T) *env {
	t.Helper()
	dir := t.TempDir()
	seed, bare := filepath.Join(dir, "seed"), filepath.Join(dir, "remote.git")
	git(t, dir, "init", "-q", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", ".")
	git(t, seed, "commit", "-q", "-m", "first")
	git(t, dir, "clone", "-q", "--bare", seed, bare)

	app, err := startup.Start(context.Background(), testutil.Config(t, testutil.NewDatabase(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)
	app.Git.GitBin = testutil.RealGit(t)
	app.Git.Remote = func(string, string) string { return bare }
	srv := httptest.NewServer(server.New(app).Handler())
	t.Cleanup(srv.Close)
	app.Planner.MCPURL = srv.URL + "/mcp"

	en := &env{t: t, app: app, srv: srv, args: filepath.Join(t.TempDir(), "args.log")}
	if err := app.Pool.QueryRow(context.Background(), `INSERT INTO projects (github_id, owner, number, title) VALUES ('P', 'acme', 1, 'Roadmap')
		RETURNING id::text`).Scan(&en.project); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Pool.Exec(context.Background(), `INSERT INTO project_repos (project_id, repo_owner, repo_name, issue_count, is_primary)
		VALUES ($1::uuid, 'acme', 'widgets', 1, true)`, en.project); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_CLAUDE_LOG", en.args)
	return en
}

func (en *env) calls(lines ...string) {
	en.t.Helper()
	f := filepath.Join(en.t.TempDir(), "calls.txt")
	if err := os.WriteFile(f, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		en.t.Fatal(err)
	}
	en.t.Setenv("FAKE_CLAUDE_MCP_CALLS", f)
	en.t.Setenv("FAKE_CLAUDE_MCP_LOG", filepath.Join(en.t.TempDir(), "mcp.log"))
}

func (en *env) wait() planner.View {
	en.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		v, err := en.app.Planner.Get(context.Background(), en.project)
		if err != nil {
			en.t.Fatal(err)
		}
		if !v.Busy {
			return v
		}
		time.Sleep(50 * time.Millisecond)
	}
	en.t.Fatal("the planner did not finish")
	return planner.View{}
}

func TestPlannerTurnPlansTicketsAndWorkStreams(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	en.calls(`list_tickets	{}`,
		`create_work_stream	{"title":"Rate limits","plan":"# Plan\n1. Gateway limits"}`,
		`create_ticket	{"title":"Limit requests per user","objective":"Cap each user at 100 requests a minute","successCriteria":"Over the cap returns 429","priority":"P1"}`)
	t.Setenv("FAKE_CLAUDE_REPLY", "I planned one work stream and one ticket.")

	v, err := en.app.Planner.Send(ctx, en.project, "Plan rate limiting for the API.")
	if err != nil {
		t.Fatal(err)
	}
	if !v.Busy || len(v.Messages) != 1 {
		t.Fatalf("the turn starts: %+v", v)
	}
	if _, err := en.app.Planner.Send(ctx, en.project, "Another message"); !errors.Is(err, planner.ErrBusy) {
		t.Fatalf("one turn at a time: %v", err)
	}
	v = en.wait()

	if len(v.Messages) != 2 || v.Messages[1].Role != "planner" || v.Messages[1].Body != "I planned one work stream and one ticket." {
		t.Fatalf("messages: %+v", v.Messages)
	}
	if len(v.Runs) != 1 || len(v.Runs[0].Actions) != 2 || v.Runs[0].Status != "succeeded" {
		t.Fatalf("the run and its actions are returned separately: %+v", v.Runs)
	}
	if v.Messages[1].RunID == nil || *v.Messages[1].RunID != v.Runs[0].ID {
		t.Fatal("the reply links to its run")
	}

	var kind, state, fileState string
	if err := en.app.Pool.QueryRow(ctx, `SELECT kind, state, file_state FROM tickets WHERE title = 'Limit requests per user'`).
		Scan(&kind, &state, &fileState); err != nil {
		t.Fatal(err)
	}
	if kind != "local" || state != "draft" || fileState != "pending" {
		t.Fatalf("the planner's ticket stays local until filing is on: %s %s %s", kind, state, fileState)
	}

	b, _ := os.ReadFile(en.args)
	a := string(b)
	for _, want := range []string{"[--permission-mode] [default]", "[--tools] [Read,Grep,Glob,Bash]", "[--json-schema]", "Plan rate limiting for the API."} {
		if !strings.Contains(a, want) {
			t.Errorf("arguments lack %s", want)
		}
	}
	left, _ := filepath.Glob(filepath.Join(en.app.Cfg.CodeRoot, "widgets-worktrees", "planner-*"))
	for _, l := range left {
		if !strings.HasSuffix(l, ".daftpunk-owned") {
			t.Errorf("the planner's workspace was not removed: %s", l)
		}
	}
}

// The planner's credential is bound to one turn and one project.
func TestPlannerToolsCheckTheTurnAndProject(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	var otherProject, foreign string
	_ = en.app.Pool.QueryRow(ctx, `INSERT INTO projects (github_id, owner, number) VALUES ('Q', 'acme', 2) RETURNING id::text`).Scan(&otherProject)
	_ = en.app.Pool.QueryRow(ctx, `INSERT INTO tickets (project_id, item_id, kind, title) VALUES ($1::uuid, 'x', 'issue', 'Elsewhere')
		RETURNING id::text`, otherProject).Scan(&foreign)

	en.calls()
	t.Setenv("FAKE_CLAUDE_REPLY", "ok")
	if _, err := en.app.Planner.Send(ctx, en.project, "Hello"); err != nil {
		t.Fatal(err)
	}
	v := en.wait()
	oldTurn := v.Messages[0].Turn

	call := func(turn, tool string, args map[string]any) string {
		token := dispatch.Sign(en.app.DispatcherKey, dispatch.Claims{Kind: "planner", Conversation: v.Conversation, Project: en.project,
			Attempt: turn, Role: "planner.system", Expires: time.Now().Add(time.Hour).Unix()})
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
		req, _ := http.NewRequest("POST", en.srv.URL+"/mcp", strings.NewReader(string(body)))
		req.Header.Set(server.MCPKeyHeader, en.app.Cfg.MCPAPIKey)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return string(out)
	}
	if out := call(oldTurn, "list_tickets", nil); !strings.Contains(out, "no longer active") {
		t.Fatalf("a finished turn's credential is refused: %s", out)
	}

	// While a turn is active, a ticket from another project is refused.
	if _, err := en.app.Pool.Exec(ctx, `UPDATE planner_conversations SET active_turn = 'live' WHERE id::text = $1`, v.Conversation); err != nil {
		t.Fatal(err)
	}
	if out := call("live", "get_ticket", map[string]any{"ticket": foreign}); !strings.Contains(out, "not in this project") {
		t.Fatalf("a ticket from another project: %s", out)
	}
	if out := call("live", "close_ticket", map[string]any{"ticket": foreign}); !strings.Contains(out, "not available") {
		t.Fatalf("an unknown tool: %s", out)
	}

	// A restart clears a turn that was running and says so in the conversation.
	n, err := planner.Recover(ctx, en.app.Pool)
	if err != nil || n != 1 {
		t.Fatalf("recover: %d %v", n, err)
	}
	v, _ = en.app.Planner.Get(ctx, en.project)
	if v.Busy || !strings.Contains(v.Messages[len(v.Messages)-1].Body, "server restarted") {
		t.Fatalf("after a restart: %+v", v)
	}
}

func TestPlannerNeedsAPrimaryRepository(t *testing.T) {
	en := setup(t)
	if _, err := en.app.Pool.Exec(context.Background(), `DELETE FROM project_repos`); err != nil {
		t.Fatal(err)
	}
	if _, err := en.app.Planner.Send(context.Background(), en.project, "Hello"); err != nil {
		t.Fatal(err)
	}
	v := en.wait()
	if len(v.Messages) != 2 || v.Messages[1].Role != "system" || !strings.Contains(v.Messages[1].Body, "primary repository") {
		t.Fatalf("a project without a repository explains itself: %+v", v.Messages)
	}
	if _, err := en.app.Planner.Send(context.Background(), en.project, "  "); err == nil {
		t.Fatal("an empty message is refused")
	}
}
