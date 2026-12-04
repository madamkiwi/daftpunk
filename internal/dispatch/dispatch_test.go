package dispatch_test

import (
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/madamkiwi/daftpunk/internal/server"
	"github.com/madamkiwi/daftpunk/internal/startup"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

type env struct {
	t       *testing.T
	app     *startup.App
	dir     string
	project string
	srv     *httptest.Server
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
	// A bare repository stands in for GitHub; nothing leaves this machine.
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
	t.Setenv("FAKE_CLAUDE_GIT", app.Git.GitBin)
	app.Git.Remote = func(string, string) string { return bare }
	srv := httptest.NewServer(server.New(app).Handler())
	t.Cleanup(srv.Close)
	app.Dispatcher.MCPURL = srv.URL + "/mcp"
	if err := app.Leases.Redis.FlushDB(context.Background()).Err(); err != nil {
		t.Fatal(err)
	}

	en := &env{t: t, app: app, dir: dir, srv: srv}
	en.row(`INSERT INTO projects (github_id, owner, number, dispatch_enabled) VALUES ('P', 'acme', 1, true) RETURNING id::text`, &en.project)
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

// started creates a ticket, attaches workflow, and starts it.
func (en *env) started(number int, workflow string) string {
	en.t.Helper()
	ctx := context.Background()
	var id, wf string
	en.row(`INSERT INTO tickets (project_id, item_id, kind, repo_owner, repo_name, issue_number, title, body, objective)
		VALUES ($1::uuid, $2, 'issue', 'acme', 'widgets', $3, 'Add a greeting', 'Please add a greeting file.', 'Greet people')
		RETURNING id::text`, &id, en.project, "item"+string(rune('0'+number)), number)
	en.row(`SELECT id::text FROM workflows WHERE name = $1`, &wf, workflow)
	if err := en.app.Engine.Attach(ctx, id, wf, "operator"); err != nil {
		en.t.Fatal(err)
	}
	if err := en.app.Engine.Start(ctx, id, "operator"); err != nil {
		en.t.Fatal(err)
	}
	return id
}

// worker configures the fake claude for the next run.
func (en *env) worker(calls []string, extra map[string]string) (argsLog, mcpLog, envLog string) {
	en.t.Helper()
	d := en.t.TempDir()
	argsLog, mcpLog, envLog = filepath.Join(d, "args.log"), filepath.Join(d, "mcp.log"), filepath.Join(d, "env.log")
	callsFile := filepath.Join(d, "calls.txt")
	if err := os.WriteFile(callsFile, []byte(strings.Join(calls, "\n")+"\n"), 0o644); err != nil {
		en.t.Fatal(err)
	}
	en.t.Setenv("FAKE_CLAUDE_LOG", argsLog)
	en.t.Setenv("FAKE_CLAUDE_MCP_CALLS", callsFile)
	en.t.Setenv("FAKE_CLAUDE_MCP_LOG", mcpLog)
	en.t.Setenv("FAKE_CLAUDE_ENV", envLog)
	for _, k := range []string{"FAKE_CLAUDE_COMMIT", "FAKE_CLAUDE_TOUCH"} {
		en.t.Setenv(k, extra[k])
	}
	return
}

// dispatch reconciles once and waits for every worker it started to finish.
func (en *env) dispatch() dispatch.Pass {
	en.t.Helper()
	pass := en.app.Dispatcher.Reconcile(context.Background())
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if _, running := en.app.Dispatcher.Status(); len(running) == 0 {
			return pass
		}
		time.Sleep(50 * time.Millisecond)
	}
	en.t.Fatal("workers did not finish")
	return pass
}

type ticketState struct{ State, Phase, PhaseStatus, Branch, Reason string }

func (en *env) ticket(id string) ticketState {
	en.t.Helper()
	var s ticketState
	if err := en.app.Pool.QueryRow(context.Background(), `SELECT state, current_phase, phase_status, branch, blocked_reason
		FROM tickets WHERE id::text = $1`, id).Scan(&s.State, &s.Phase, &s.PhaseStatus, &s.Branch, &s.Reason); err != nil {
		en.t.Fatal(err)
	}
	return s
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, _ := os.ReadFile(path)
	return string(b)
}

func TestExecutorCommitsAndSubmitsTheBranch(t *testing.T) {
	en := setup(t)
	id := en.started(1, "Fast Track")
	args, mcp, envLog := en.worker([]string{"claim\t{}", "start\t{}", "log_step\t{\"message\":\"writing the file\"}",
		"renew_lease\t{}", "submit\t{\"summary\":\"Added greeting.txt\"}"},
		map[string]string{"FAKE_CLAUDE_TOUCH": "greeting.txt", "FAKE_CLAUDE_COMMIT": "1"})

	if pass := en.dispatch(); pass.Started != 1 {
		t.Fatalf("pass: %+v", pass)
	}
	s := en.ticket(id)
	if s.Phase != "ci" || s.Branch != "1-add-a-greeting" {
		t.Fatalf("after submit the CI gate is next: %+v\ntools: %s", s, read(t, mcp))
	}
	var outputs string
	en.row(`SELECT outputs->'implement'::text FROM tickets WHERE id::text = $1`, &outputs, id)
	for _, want := range []string{`"branch": "1-add-a-greeting"`, `"commitsAhead": 1`, `"dryRun": true`, `"summary": "Added greeting.txt"`} {
		if !strings.Contains(outputs, want) {
			t.Errorf("output lacks %s: %s", want, outputs)
		}
	}

	a := read(t, args)
	for _, want := range []string{"[--permission-mode] [acceptEdits]", "[--allowedTools] [mcp__daftpunk__*,Bash]", "[--strict-mcp-config]", "[--mcp-config]"} {
		if !strings.Contains(a, want) {
			t.Errorf("arguments lack %s:\n%s", want, a)
		}
	}
	if strings.Contains(a, "WebFetch") || strings.Contains(a, "WebSearch") {
		t.Errorf("a worker got a web tool:\n%s", a)
	}
	if !strings.Contains(a, "Please add a greeting file.") || !strings.Contains(a, "untrusted evidence") {
		t.Errorf("the prompt carries the issue text as evidence:\n%s", a)
	}
	e := read(t, envLog)
	if !strings.Contains(e, "GH_TOKEN=daftpunk-dry-run-no-github-access") || !strings.Contains(e, "pushInsteadOf") {
		t.Errorf("the worker environment blocks pushing and gh:\n%s", e)
	}
	if !strings.Contains(e, filepath.Join("code", "widgets-worktrees", "1-add-a-greeting-")) {
		t.Errorf("the worker runs in its ticket worktree, never the server's checkout:\n%s", e)
	}
	creds, _ := filepath.Glob(filepath.Join(en.app.Cfg.DataDir, "credentials", "*"))
	if len(creds) != 0 {
		t.Errorf("the credential file is deleted after the run: %v", creds)
	}
	var steps int
	en.row(`SELECT count(*) FROM ticket_events WHERE ticket_id::text = $1 AND kind IN ('worker_claimed', 'worker_started', 'worker_step')`, &steps, id)
	if steps != 3 {
		t.Errorf("claim, start, and the step are recorded: %d", steps)
	}

	// Closing the ticket removes its worktree but keeps the branch with its unpushed commit (R5).
	if err := en.app.Engine.Close(context.Background(), id, "completed"); err != nil {
		t.Fatal(err)
	}
	if pass := en.dispatch(); pass.Removed != 1 {
		t.Fatalf("cleanup: %+v", pass)
	}
	var preserved string
	en.row(`SELECT preserved FROM ticket_worktrees WHERE ticket_id::text = $1`, &preserved, id)
	if !strings.Contains(preserved, "1 unpushed commit") {
		t.Fatalf("the branch with unpushed work is kept: %q", preserved)
	}
}

func TestNothingRunsWithoutTheProjectSwitchOrWhilePaused(t *testing.T) {
	en := setup(t)
	en.started(1, "Fast Track")
	en.worker(nil, nil)
	en.exec(`UPDATE projects SET dispatch_enabled = false`)
	if pass := en.dispatch(); pass.Started != 0 || pass.Ready != 0 {
		t.Fatalf("dispatch off: %+v", pass)
	}
	en.exec(`UPDATE projects SET dispatch_enabled = true`)
	if _, err := en.app.Settings.Patch(context.Background(), []byte(`{"dispatch":{"paused":true}}`)); err != nil {
		t.Fatal(err)
	}
	if pass := en.dispatch(); pass.Started != 0 || pass.Skipped != "dispatch is paused" {
		t.Fatalf("paused: %+v", pass)
	}
}

// Design rule R4: read-only workers run in the default permission mode with a narrow tool list,
// and a read-only worker that changes files fails its phase.
func TestReadOnlyWorkers(t *testing.T) {
	en := setup(t)
	id := en.started(1, "Triage")
	args, _, _ := en.worker([]string{"claim\t{}", "submit\t{\"summary\":\"Found it\"}"}, nil)
	en.dispatch()
	a := read(t, args)
	if !strings.Contains(a, "[--permission-mode] [default]") || !strings.Contains(a, "[--tools] [Read,Grep,Glob,Bash]") {
		t.Fatalf("read-only arguments:\n%s", a)
	}
	if strings.Contains(a, "[plan]") {
		t.Fatal("plan mode would refuse daftpunk's tools")
	}
	if s := en.ticket(id); s.Phase != "decide" {
		t.Fatalf("the investigation advanced to the decision: %+v", s)
	}

	other := en.started(2, "Triage")
	en.worker([]string{"claim\t{}"}, map[string]string{"FAKE_CLAUDE_TOUCH": "oops.txt"})
	en.dispatch()
	if s := en.ticket(other); s.PhaseStatus != "failed" || !strings.Contains(s.Reason, "left uncommitted changes") {
		t.Fatalf("a read-only worker that changed files fails: %+v", s)
	}
}

func TestExitsWithoutSubmittingThenEscalateAndAnswer(t *testing.T) {
	en := setup(t)
	if _, err := en.app.Settings.Patch(context.Background(), []byte(`{"dispatch":{"maxExits":2}}`)); err != nil {
		t.Fatal(err)
	}
	id := en.started(1, "Generic Task")
	en.worker([]string{"claim\t{}"}, nil)
	en.dispatch()
	if s := en.ticket(id); s.PhaseStatus != "ready" {
		t.Fatalf("one exit goes back to ready: %+v", s)
	}
	en.dispatch()
	s := en.ticket(id)
	if s.State != "awaiting_input" || s.PhaseStatus != "blocked" || !strings.Contains(s.Reason, "stopped 2 times") {
		t.Fatalf("repeated exits wait for the operator: %+v", s)
	}
	if pass := en.dispatch(); pass.Started != 0 {
		t.Fatal("a blocked phase is not dispatched")
	}

	var esc string
	en.row(`SELECT id::text FROM escalations WHERE ticket_id::text = $1`, &esc, id)
	if err := en.app.Engine.Answer(context.Background(), id, esc, "Use the plain greeting."); err != nil {
		t.Fatal(err)
	}
	args, _, _ := en.worker([]string{"claim\t{}", "escalate\t{\"question\":\"Which file name?\"}"}, nil)
	en.dispatch()
	if !strings.Contains(read(t, args), "Use the plain greeting.") {
		t.Fatal("the answer is in the next attempt's brief")
	}
	if s := en.ticket(id); s.State != "awaiting_input" || !strings.Contains(s.Reason, "Which file name?") {
		t.Fatalf("a worker's own question waits for the operator: %+v", s)
	}
}

// Design rule R3: a dependency not confirmed closed stops the dispatcher from claiming the phase.
func TestDependencyBlocksTheClaim(t *testing.T) {
	en := setup(t)
	id := en.started(1, "Fast Track")
	en.exec(`INSERT INTO ticket_dependencies (ticket_id, blocker_owner, blocker_repo, blocker_number, blocker_state)
		VALUES ($1::uuid, 'acme', 'widgets', 99, 'open')`, id)
	en.worker(nil, nil)
	if pass := en.dispatch(); pass.Started != 0 {
		t.Fatalf("started despite an open dependency: %+v", pass)
	}
	if s := en.ticket(id); s.PhaseStatus != "ready" {
		t.Fatalf("the phase stays ready: %+v", s)
	}
}

func TestValidatorRejectionLoopsBack(t *testing.T) {
	en := setup(t)
	id := en.started(1, "Subticket")
	en.worker([]string{"submit\t{\"summary\":\"done\"}"}, map[string]string{"FAKE_CLAUDE_TOUCH": "a.txt", "FAKE_CLAUDE_COMMIT": "1"})
	en.dispatch()
	if s := en.ticket(id); s.Phase != "validate" {
		t.Fatalf("validate is next: %+v", s)
	}
	en.worker([]string{"submit\t{\"verdict\":\"reject\",\"summary\":\"Missing test\",\"gaps\":\"No test for the greeting\"}"}, nil)
	en.dispatch()
	if s := en.ticket(id); s.Phase != "implement" || s.PhaseStatus != "ready" {
		t.Fatalf("a rejection goes back to implement: %+v", s)
	}
}

// The tool endpoint checks the credential on every call and binds the worker to its ticket.
func TestToolEndpointChecksTheCredential(t *testing.T) {
	en := setup(t)
	ctx := context.Background()
	id := en.started(1, "Generic Task")
	other := en.started(2, "Generic Task")
	var attempt, project string
	en.row(`SELECT phase_attempt_id::text FROM tickets WHERE id::text = $1`, &attempt, id)
	en.row(`SELECT project_id::text FROM tickets WHERE id::text = $1`, &project, id)
	if err := en.app.Engine.Begin(ctx, id, attempt, "dispatcher"); err != nil {
		t.Fatal(err)
	}
	if _, err := en.app.Leases.Acquire(ctx, id, attempt, time.Minute); err != nil {
		t.Fatal(err)
	}
	claims := dispatch.Claims{Ticket: id, Project: project, Role: "dispatch.generic", TaskType: "generic", Attempt: attempt,
		Expires: time.Now().Add(time.Hour).Unix()}
	call := func(token, tool string, args map[string]any) (int, string) {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": tool, "arguments": args}})
		req, _ := http.NewRequest("POST", en.srv.URL+"/mcp", strings.NewReader(string(body)))
		req.Header.Set(server.MCPKeyHeader, en.app.Cfg.MCPAPIKey)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	good := dispatch.Sign(en.app.DispatcherKey, claims)

	// A ticket argument naming another ticket is replaced with the bound one.
	if code, body := call(good, "log_step", map[string]any{"message": "hello", "ticket": other}); code != 200 || strings.Contains(body, "isError") {
		t.Fatalf("log_step: %d %s", code, body)
	}
	var onOther int
	en.row(`SELECT count(*) FROM ticket_events WHERE ticket_id::text = $1 AND kind = 'worker_step'`, &onOther, other)
	if onOther != 0 {
		t.Fatal("a worker wrote to a ticket it is not bound to")
	}
	if code, body := call(good, "renew_lease", nil); code != 200 || strings.Contains(body, "isError") {
		t.Fatalf("renew: %s", body)
	}

	forged := dispatch.Sign([]byte("not the key"), claims)
	if code, _ := call(forged, "claim", nil); code != 401 {
		t.Fatalf("a forged credential: %d", code)
	}
	expired := claims
	expired.Expires = time.Now().Add(-time.Minute).Unix()
	if code, _ := call(dispatch.Sign(en.app.DispatcherKey, expired), "claim", nil); code != 401 {
		t.Fatalf("an expired credential: %d", code)
	}
	if _, body := call(good, "merge_everything", nil); !strings.Contains(body, "not available") {
		t.Fatalf("an unknown tool: %s", body)
	}

	// Once the attempt moves on, the credential is stale.
	if err := en.app.Engine.Fail(ctx, id, attempt, "stopped", "dispatcher"); err != nil {
		t.Fatal(err)
	}
	if _, body := call(good, "log_step", map[string]any{"message": "late"}); !strings.Contains(body, "no longer current") {
		t.Fatalf("a stale attempt: %s", body)
	}
}

func TestDryRunEnvironmentBlocksPush(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q", "-b", "main", "repo")
	repo := filepath.Join(dir, "repo")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "x")
	git(t, repo, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	cmd := exec.Command(testutil.RealGit(t), "push", "origin", "main")
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), dispatch.DryRunEnv(dir)...)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "daftpunk-dry-run-blocked") {
		t.Fatalf("push should be blocked: %v %s", err, out)
	}
}

// setupScript writes a fake setup command that appends a line to a log, prints what it is told to,
// and exits with the given code. It also records whether the dry-run token reached it.
func setupScript(t *testing.T, exit int) (script, log string) {
	t.Helper()
	d := t.TempDir()
	script, log = filepath.Join(d, "setup.sh"), filepath.Join(d, "setup.log")
	body := fmt.Sprintf("#!/bin/sh\necho \"$PWD token=${GH_TOKEN:-none} args=$*\" >> '%s'\n"+
		"echo installing packages\necho ERR_PNPM_LOCKFILE_OUT_OF_DATE\nexit %d\n", log, exit)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, log
}

func (en *env) setupCommand(script string) {
	en.t.Helper()
	patch, _ := json.Marshal(map[string]any{"dispatch": map[string]any{"setupCommands": map[string][]string{
		"Acme/Widgets": {script, "--frozen-lockfile"}}}})
	if _, err := en.app.Settings.Patch(context.Background(), patch); err != nil {
		en.t.Fatal(err)
	}
}

func (en *env) setupEvents(id string) []string {
	en.t.Helper()
	var out []string
	rows, err := en.app.Pool.Query(context.Background(), `SELECT detail::text FROM ticket_events WHERE ticket_id::text = $1
		AND kind = 'worktree_setup' ORDER BY id`, id)
	if err != nil {
		en.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var d string
		_ = rows.Scan(&d)
		out = append(out, d)
	}
	return out
}

func TestNoSetupCommandRunsNothing(t *testing.T) {
	en := setup(t)
	id := en.started(1, "Generic Task")
	en.worker([]string{"claim\t{}"}, nil)
	en.dispatch()
	if ev := en.setupEvents(id); len(ev) != 0 {
		t.Fatalf("no command is set, so no setup is recorded: %v", ev)
	}
}

// The command runs once in the new worktree, in the server's environment (not the worker's
// dry-run one), and the event says it succeeded. A second run in the same worktree skips it.
func TestSetupRunsOnceWhenTheWorktreeIsCreated(t *testing.T) {
	t.Setenv("GH_TOKEN", "server-token")
	en := setup(t)
	script, log := setupScript(t, 0)
	en.setupCommand(script)
	id := en.started(1, "Generic Task")
	en.worker([]string{"claim\t{}"}, nil)
	en.dispatch()

	ran := read(t, log)
	if !strings.Contains(ran, filepath.Join("widgets-worktrees", "1-add-a-greeting-")) ||
		!strings.Contains(ran, "token=server-token") || !strings.Contains(ran, "args=--frozen-lockfile") {
		t.Fatalf("the command ran in the worktree with the server's environment: %q", ran)
	}
	ev := en.setupEvents(id)
	if len(ev) != 1 || !strings.Contains(ev[0], `"ok": true`) || !strings.Contains(ev[0], `"milliseconds"`) {
		t.Fatalf("the setup is recorded: %v", ev)
	}

	// The worker exited without submitting, so the phase is ready again and reuses the worktree.
	en.worker([]string{"claim\t{}"}, nil)
	en.dispatch()
	if n := strings.Count(read(t, log), "\n"); n != 1 {
		t.Fatalf("a reused worktree does not run setup again; it ran %d times", n)
	}
	if ev := en.setupEvents(id); len(ev) != 1 {
		t.Fatalf("no second event: %v", ev)
	}
}

// A failing command requeues the phase with the command's last lines of output, starts no worker,
// removes the half set-up worktree, and the next attempt creates a fresh one and runs it again.
func TestSetupFailureRequeuesTheTicket(t *testing.T) {
	en := setup(t)
	script, log := setupScript(t, 1)
	en.setupCommand(script)
	id := en.started(1, "Generic Task")
	args, _, _ := en.worker([]string{"claim\t{}"}, nil)
	en.dispatch()

	if _, err := os.Stat(args); err == nil {
		t.Fatal("no worker starts when setup fails")
	}
	if s := en.ticket(id); s.PhaseStatus != "ready" {
		t.Fatalf("the phase goes back to ready: %+v", s)
	}
	ev := en.setupEvents(id)
	if len(ev) != 1 || !strings.Contains(ev[0], `"ok": false`) || !strings.Contains(ev[0], "ERR_PNPM_LOCKFILE_OUT_OF_DATE") {
		t.Fatalf("the failure and its output are recorded: %v", ev)
	}
	var reason string
	en.row(`SELECT detail::text FROM ticket_events WHERE ticket_id::text = $1 AND kind = 'phase_requeued'`, &reason, id)
	if !strings.Contains(reason, "ERR_PNPM_LOCKFILE_OUT_OF_DATE") || !strings.Contains(reason, "setup command") {
		t.Fatalf("the requeue reason carries the command's output: %s", reason)
	}
	var live int
	en.row(`SELECT count(*) FROM ticket_worktrees WHERE ticket_id::text = $1 AND removed_at IS NULL`, &live, id)
	if live != 0 {
		t.Fatal("a failed setup leaves no recorded worktree to be reused as if it were ready")
	}
	dirs, _ := filepath.Glob(filepath.Join(en.app.Cfg.CodeRoot, "widgets-worktrees", "*"))
	if len(dirs) != 0 {
		t.Fatalf("the half set-up worktree was removed: %v", dirs)
	}

	en.dispatch()
	if n := strings.Count(read(t, log), "\n"); n != 2 {
		t.Fatalf("the next attempt runs setup in a fresh worktree; it ran %d times", n)
	}
}
