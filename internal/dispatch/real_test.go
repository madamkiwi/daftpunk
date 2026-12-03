package dispatch_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

// TestRealWorker runs one real Claude Code worker on a scratch repository. It is skipped unless
// DAFTPUNK_REAL_CLAUDE=1, because it spends plan usage. Nothing touches GitHub: the remote is a
// local bare repository and the ticket exists only in a throwaway database.
func TestRealWorker(t *testing.T) {
	if os.Getenv("DAFTPUNK_REAL_CLAUDE") != "1" {
		t.Skip("set DAFTPUNK_REAL_CLAUDE=1 to run a real Claude Code worker")
	}
	claude := ""
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.Clean(dir) == testutil.FakeBin() {
			continue
		}
		if p := filepath.Join(dir, "claude"); fileExists(p) {
			claude = p
			break
		}
	}
	if claude == "" {
		t.Skip("claude is not installed")
	}
	en := setup(t)
	en.app.Harness.(*harness.Claude).Bin = claude
	// The worker must see the real git, not the fake programs the other tests put first.
	var realPath []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.Clean(dir) != testutil.FakeBin() {
			realPath = append(realPath, dir)
		}
	}
	t.Setenv("PATH", strings.Join(realPath, string(os.PathListSeparator)))
	for _, k := range []string{"FAKE_CLAUDE_LOG", "FAKE_CLAUDE_MCP_CALLS"} {
		t.Setenv(k, "")
	}
	id := en.started(1, "Generic Task")
	en.exec(`UPDATE tickets SET title = 'Add a hello file', objective = 'Add hello.txt at the repository root containing exactly: hello from daftpunk',
		success_criteria = 'hello.txt exists with that one line and is committed on the ticket branch', body = '' WHERE id::text = $1`, id)

	pass := en.app.Dispatcher.Reconcile(context.Background())
	if pass.Started != 1 {
		t.Fatalf("pass: %+v", pass)
	}
	deadline := time.Now().Add(8 * time.Minute)
	for time.Now().Before(deadline) {
		if _, running := en.app.Dispatcher.Status(); len(running) == 0 {
			break
		}
		time.Sleep(2 * time.Second)
	}

	var state, wf, phaseStatus, reason, outputs, events string
	en.row(`SELECT state || '|' || workflow_status || '|' || phase_status || '|' || blocked_reason || '|' || outputs::text FROM tickets WHERE id::text = $1`, &state, id)
	parts := strings.SplitN(state, "|", 5)
	state, wf, phaseStatus, reason, outputs = parts[0], parts[1], parts[2], parts[3], parts[4]
	en.row(`SELECT string_agg(kind, ', ' ORDER BY id) FROM ticket_events WHERE ticket_id::text = $1`, &events, id)
	var run string
	en.row(`SELECT status || ' ' || coalesce(model, '') || ' cost ' || cost_usd::text || ' turns ' || turns FROM runs WHERE kind = 'dispatch' ORDER BY created_at DESC LIMIT 1`, &run)
	t.Logf("run: %s", run)
	t.Logf("ticket: state=%s workflow=%s phase=%s reason=%q", state, wf, phaseStatus, reason)
	t.Logf("events: %s", events)
	t.Logf("outputs: %s", outputs)

	var path, branch string
	en.row(`SELECT path || '|' || branch FROM ticket_worktrees WHERE ticket_id::text = $1`, &path, id)
	path, branch, _ = strings.Cut(path, "|")
	out, _ := exec.Command(testutil.RealGit(t), "-C", path, "log", "--oneline", "-3").CombinedOutput()
	t.Logf("branch %s log:\n%s", branch, out)
	body, _ := os.ReadFile(filepath.Join(path, "hello.txt"))
	t.Logf("hello.txt: %q", body)

	if wf != "finished" || state != "closed" {
		t.Fatalf("the worker should have submitted and finished the workflow")
	}
	if strings.TrimSpace(string(body)) != "hello from daftpunk" {
		t.Fatalf("hello.txt: %q", body)
	}
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}
