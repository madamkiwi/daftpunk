package dispatch_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/dispatch"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

// commandFlow adds a workflow that runs the command "report" and then asks for approval.
func (en *env) commandFlow() {
	en.t.Helper()
	name, desc := "Run and ask", ""
	phases := []workflow.Phase{
		{Key: "report", Name: "Report", Type: "action", Action: "run_command", Command: "report"},
		{Key: "decide", Name: "Decide", Type: "gate", Conditions: []workflow.Condition{{Type: "human_approval"}}},
	}
	store := &workflow.Store{Pool: en.app.Pool}
	if _, err := store.Create(context.Background(), workflow.Input{Name: &name, Description: &desc, Phases: &phases}); err != nil {
		en.t.Fatal(err)
	}
}

// setReport saves the command "report" as a script with the given body, and returns its folder.
func (en *env) setReport(repo, body string) string {
	en.t.Helper()
	return en.setReportWith(repo, body, nil)
}

// setReportWith is setReport with more settings on the command, such as safeToRepeat.
func (en *env) setReportWith(repo, body string, extra map[string]any) string {
	en.t.Helper()
	dir := en.t.TempDir()
	script := filepath.Join(dir, "report.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		en.t.Fatal(err)
	}
	cmd := map[string]any{"repo": repo, "dir": dir, "command": []string{script, "weekly"}}
	for k, v := range extra {
		cmd[k] = v
	}
	patch, _ := json.Marshal(map[string]any{"dispatch": map[string]any{"commands": map[string]any{"report": cmd}}})
	if _, err := en.app.Settings.Patch(context.Background(), patch); err != nil {
		en.t.Fatal(err)
	}
	return dir
}

func (en *env) lastAttempt(id, phase string) (status, output, problem string, n int) {
	en.t.Helper()
	en.row(`SELECT count(*) FROM phase_attempts WHERE ticket_id::text = $1 AND phase_key = $2`, &n, id, phase)
	if n > 0 {
		var row []byte
		en.row(`SELECT json_build_array(status, coalesce(output->>'output', ''), error)::text FROM phase_attempts
			WHERE ticket_id::text = $1 AND phase_key = $2 ORDER BY attempt DESC LIMIT 1`, &row, id, phase)
		var parts [3]string
		if err := json.Unmarshal(row, &parts); err != nil {
			en.t.Fatal(err)
		}
		status, output, problem = parts[0], parts[1], parts[2]
	}
	return
}

// A command runs in the operator's folder, not the ticket's worktree, and knows where the worktree
// is. It does not see daftpunk's own settings. What it printed is shown before the approval.
func TestCommandRunsInTheOperatorsFolder(t *testing.T) {
	t.Setenv("DAFTPUNK_MCP_API_KEY", "server-secret")
	en := setup(t)
	en.commandFlow()
	dir := en.setReport("Acme/Widgets", `echo "in=$PWD args=$* key=${DAFTPUNK_MCP_API_KEY:-none} ticket=$DAFTPUNK_TICKET"
test -f "$DAFTPUNK_WORKTREE/README.md" && echo found the worktree`)
	id := en.started(1, "Run and ask")
	args, _, _ := en.worker(nil, nil)
	en.dispatch()

	status, out, problem, _ := en.lastAttempt(id, "report")
	real, _ := filepath.EvalSymlinks(dir)
	if status != "succeeded" || !strings.Contains(out, "args=weekly key=none ticket=acme/widgets#1") ||
		!strings.Contains(out, "found the worktree") || !(strings.Contains(out, "in="+dir) || strings.Contains(out, "in="+real)) {
		t.Fatalf("status %q, output %q, error %q", status, out, problem)
	}
	if _, err := os.Stat(args); err == nil {
		t.Fatal("a command phase starts no Claude Code worker")
	}
	tw, err := (&workflow.Store{Pool: en.app.Pool}).ForTicket(context.Background(), id)
	if err != nil || tw.Phases[0].Output != out || !tw.Phases[1].Current || tw.Phases[1].Status != "blocked" {
		t.Fatalf("the output is shown and the gate waits: %+v %v", tw, err)
	}
}

// A failure stops the workflow with the command's own words, and nothing repeats it.
func TestFailedCommandIsNotRepeated(t *testing.T) {
	en := setup(t)
	en.commandFlow()
	en.setReport("acme/widgets", `echo "the database said no" >&2; exit 3`)
	id := en.started(1, "Run and ask")
	en.dispatch()
	en.dispatch()
	status, _, problem, n := en.lastAttempt(id, "report")
	if status != "failed" || n != 1 || !strings.Contains(problem, "the database said no") || !strings.Contains(problem, "exit status 3") {
		t.Fatalf("status %q after %d attempts: %q", status, n, problem)
	}
}

// Only a command the operator set, for this ticket's repository, ever runs.
func TestCommandIsLimitedToWhatTheOperatorSet(t *testing.T) {
	en := setup(t)
	en.commandFlow()
	id := en.started(1, "Run and ask")
	en.dispatch()
	if status, _, problem, _ := en.lastAttempt(id, "report"); status != "failed" || !strings.Contains(problem, `no command named "report"`) {
		t.Fatalf("an unknown command: %q %q", status, problem)
	}
	mark := filepath.Join(t.TempDir(), "ran")
	en.setReport("acme/other", fmt.Sprintf("touch '%s'", mark))
	id = en.started(2, "Run and ask")
	en.dispatch()
	if status, _, problem, _ := en.lastAttempt(id, "report"); status != "failed" || !strings.Contains(problem, "is set for acme/other") {
		t.Fatalf("another repository's command: %q %q", status, problem)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the other repository's command must not run")
	}
}

// A command that was running when the server stopped may have written something, so it fails and
// waits for the operator.
func TestInterruptedCommandWaitsForTheOperator(t *testing.T) {
	en := setup(t)
	en.commandFlow()
	id := en.started(1, "Run and ask")
	var attempt string
	en.row(`SELECT phase_attempt_id::text FROM tickets WHERE id::text = $1`, &attempt, id)
	if err := en.app.Engine.Begin(context.Background(), id, attempt, "dispatcher"); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatch.Recover(context.Background(), en.app.Pool, en.app.Engine, 3); err != nil {
		t.Fatal(err)
	}
	if status, _, problem, _ := en.lastAttempt(id, "report"); status != "failed" || !strings.Contains(problem, "outcome is unknown") {
		t.Fatalf("%q %q", status, problem)
	}
}

func TestCommandSettingsAreChecked(t *testing.T) {
	en := setup(t)
	for want, c := range map[string]map[string]any{
		"needs a repo":                      {"dir": "/tmp", "command": []string{"true"}},
		"absolute path":                     {"repo": "a/b", "dir": "tools", "command": []string{"true"}},
		"needs a command":                   {"repo": "a/b", "dir": "/tmp"},
		"retryExitCodes needs safeToRepeat": {"repo": "a/b", "dir": "/tmp", "command": []string{"true"}, "retryExitCodes": []int{75}},
		"between 1 and 255":                 {"repo": "a/b", "dir": "/tmp", "command": []string{"true"}, "safeToRepeat": true, "retryExitCodes": []int{0}},
	} {
		patch, _ := json.Marshal(map[string]any{"dispatch": map[string]any{"commands": map[string]any{"x": c}}})
		if _, err := en.app.Settings.Patch(context.Background(), patch); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q, got %v", want, err)
		}
	}
}

// Closing the ticket stops a running command and what it started, and the history says so.
func TestClosingTheTicketStopsTheCommand(t *testing.T) {
	en := setup(t)
	en.commandFlow()
	mark := filepath.Join(t.TempDir(), "late")
	en.setReport("acme/widgets", fmt.Sprintf("echo started; (sleep 3; touch '%s') & wait", mark))
	id := en.started(1, "Run and ask")
	en.app.Dispatcher.Reconcile(context.Background())
	for i := 0; i < 100; i++ {
		if _, running := en.app.Dispatcher.Status(); len(running) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if err := en.app.Engine.Close(context.Background(), id, "closed by the operator"); err != nil {
		t.Fatal(err)
	}
	en.app.Dispatcher.Reconcile(context.Background()) // what the tickets event does
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, running := en.app.Dispatcher.Status(); len(running) == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	var detail string
	en.row(`SELECT coalesce((SELECT detail::text FROM ticket_events WHERE ticket_id::text = $1 AND kind = 'command_stopped'), '')`, &detail, id)
	if !strings.Contains(detail, "started") || !strings.Contains(detail, "may have written") {
		t.Fatalf("the stop was not recorded: %q", detail)
	}
	var held bool
	en.row(`SELECT EXISTS (SELECT 1 FROM phase_attempts WHERE ticket_id::text = $1 AND process_running)`, &held, id)
	if held {
		t.Fatal("the process is over, so it must not hold the queue")
	}
	time.Sleep(3500 * time.Millisecond)
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("a child outlived the closed ticket")
	}
}

// A safe command that exits with a retry code waits and runs again, three runs in all. The wait
// holds no worker, and after the third run the phase fails with one comment.
func TestSafeCommandRetriesThenGivesUp(t *testing.T) {
	en := setup(t)
	en.commandFlow()
	if _, err := en.app.Settings.Patch(context.Background(), []byte(`{"github": {"commentStatus": true}}`)); err != nil {
		t.Fatal(err)
	}
	count := filepath.Join(t.TempDir(), "runs")
	en.setReportWith("acme/widgets", fmt.Sprintf("echo x >> '%s'; exit 75", count),
		map[string]any{"safeToRepeat": true, "retryExitCodes": []int{75}})
	runs := func() int {
		b, _ := os.ReadFile(count)
		return strings.Count(string(b), "x")
	}
	id := en.started(1, "Run and ask")
	en.dispatch()
	var attempt, status string
	en.row(`SELECT phase_attempt_id::text FROM tickets WHERE id::text = $1`, &attempt, id)
	en.row(`SELECT status || ':' || retries FROM phase_attempts WHERE id::text = $1`, &status, attempt)
	if runs() != 1 || status != "ready:1" {
		t.Fatalf("after one run: %d runs, attempt %q", runs(), status)
	}
	var failedComments int
	en.row(`SELECT count(*) FROM issue_comments WHERE ticket_id::text = $1 AND kind = 'failed'`, &failedComments, id)
	if failedComments != 0 {
		t.Fatal("a retry must not comment on the issue")
	}
	en.dispatch()
	if runs() != 1 {
		t.Fatalf("it must wait before running again, ran %d times", runs())
	}
	for i := 2; i <= 3; i++ {
		if _, err := en.app.Pool.Exec(context.Background(), `UPDATE phase_attempts SET retry_at = now() - interval '1 second' WHERE id::text = $1`, attempt); err != nil {
			t.Fatal(err)
		}
		en.dispatch()
		if runs() != i {
			t.Fatalf("expected %d runs, got %d", i, runs())
		}
	}
	st, _, problem, _ := en.lastAttempt(id, "report")
	if st != "failed" || !strings.Contains(problem, "gave up after 3 tries") {
		t.Fatalf("%q %q", st, problem)
	}
	var comments int
	en.row(`SELECT count(*) FROM issue_comments WHERE ticket_id::text = $1 AND kind = 'failed'`, &comments, id)
	if comments != 1 {
		t.Fatalf("one comment when it gives up, got %d", comments)
	}
}

// Another exit code, and a command not marked safe, still wait for the operator.
func TestOtherExitCodesAreNotRetried(t *testing.T) {
	en := setup(t)
	en.commandFlow()
	en.setReportWith("acme/widgets", "exit 3", map[string]any{"safeToRepeat": true, "retryExitCodes": []int{75}})
	id := en.started(1, "Run and ask")
	en.dispatch()
	if st, _, _, n := en.lastAttempt(id, "report"); st != "failed" || n != 1 {
		t.Fatalf("%q after %d attempts", st, n)
	}
}

// After a restart, a command marked safe when it began waits to run again. One with no such record
// fails as before.
func TestRecoverRetriesOnlyASafeCommand(t *testing.T) {
	for _, safe := range []bool{true, false} {
		en := setup(t)
		en.commandFlow()
		id := en.started(1, "Run and ask")
		var attempt string
		en.row(`SELECT phase_attempt_id::text FROM tickets WHERE id::text = $1`, &attempt, id)
		if err := en.app.Engine.Begin(context.Background(), id, attempt, "dispatcher"); err != nil {
			t.Fatal(err)
		}
		if safe {
			if ok, err := en.app.Engine.Signal(context.Background(), id, attempt, "safeToRepeat", true); err != nil || !ok {
				t.Fatal(ok, err)
			}
		}
		if _, err := dispatch.Recover(context.Background(), en.app.Pool, en.app.Engine, 3); err != nil {
			t.Fatal(err)
		}
		var st string
		en.row(`SELECT status || ':' || (retry_at IS NOT NULL)::text FROM phase_attempts WHERE id::text = $1`, &st, attempt)
		if want := map[bool]string{true: "ready:true", false: "failed:false"}[safe]; st != want {
			t.Fatalf("safe=%v: got %q, want %q", safe, st, want)
		}
	}
}
