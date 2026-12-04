package dispatch_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/dispatch"
	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/gitx"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

const greetingBranch = "1-add-a-greeting"

// identity gives the server's own rebases and merges an author, as the operator's git config does.
func identity(t *testing.T) {
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "daftpunk test")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "test@example.com")
	}
}

func output(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command(testutil.RealGit(t), append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// onGitHub commits a file to the pull request branch from somewhere else, as applying a review
// suggestion or a teammate's push does, and returns the new remote head.
func (en *env) onGitHub(file, content string) string {
	en.t.Helper()
	dir := filepath.Join(en.t.TempDir(), "elsewhere")
	git(en.t, en.t.TempDir(), "clone", "-q", "--branch", greetingBranch, en.dir+"/remote.git", dir)
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		en.t.Fatal(err)
	}
	git(en.t, dir, "add", ".")
	git(en.t, dir, "commit", "-q", "-m", "Update "+file)
	git(en.t, dir, "push", "-q", "origin", greetingBranch)
	return output(en.t, dir, "rev-parse", "HEAD")
}

// commitLocally commits a file in the ticket's worktree, as a worker does.
func (en *env) commitLocally(id, file, content string) string {
	en.t.Helper()
	var path string
	en.row(`SELECT path FROM ticket_worktrees WHERE ticket_id::text = $1 AND removed_at IS NULL`, &path, id)
	if err := os.WriteFile(filepath.Join(path, file), []byte(content), 0o644); err != nil {
		en.t.Fatal(err)
	}
	git(en.t, path, "add", ".")
	git(en.t, path, "commit", "-q", "-m", "Local change to "+file)
	return path
}

func (en *env) events(id, kind string) []string {
	en.t.Helper()
	rows, err := en.app.Pool.Query(context.Background(), `SELECT detail::text FROM ticket_events WHERE ticket_id::text = $1 AND kind = $2
		ORDER BY created_at`, id, kind)
	if err != nil {
		en.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		_ = rows.Scan(&d)
		out = append(out, d)
	}
	return out
}

func isAncestor(t *testing.T, repo, a, b string) bool {
	return exec.Command(testutil.RealGit(t), "-C", repo, "merge-base", "--is-ancestor", a, b).Run() == nil
}

// A commit added on GitHub while the worker worked is rebased under the worker's commits, and the
// push stays a fast-forward: nothing on GitHub is overwritten.
func TestPublishRebasesOntoCommitsAddedOnGitHub(t *testing.T) {
	identity(t)
	en := setup(t)
	gh := withGitHub(en, true, false)
	id := en.started(1, "Fast Track")
	en.implement(id)

	remote := en.onGitHub("suggestion.txt", "applied on GitHub\n")
	en.commitLocally(id, "more.txt", "the worker's next change\n")
	if _, err := en.app.Tools.Publisher.Publish(context.Background(), id, "again"); err != nil {
		t.Fatalf("publishing after a commit on GitHub: %v", err)
	}
	head, bare := gh.head(greetingBranch), en.dir+"/remote.git"
	if !isAncestor(t, bare, remote, head) {
		t.Fatal("the commit added on GitHub was overwritten")
	}
	files := output(t, bare, "ls-tree", "--name-only", head)
	if !strings.Contains(files, "suggestion.txt") || !strings.Contains(files, "more.txt") {
		t.Fatalf("both changes are on the branch: %s", files)
	}
	if ev := en.events(id, "branch_synced"); len(ev) != 1 || !strings.Contains(ev[0], `"rebase"`) {
		t.Fatalf("the sync is recorded: %v", ev)
	}
}

// When the commits conflict, nothing is pushed, the worktree is left on the worker's commits with
// the remote commit fetched, and the worker is told how to finish.
func TestPublishConflictIsHandedToTheWorker(t *testing.T) {
	identity(t)
	en := setup(t)
	gh := withGitHub(en, true, false)
	id := en.started(1, "Fast Track")
	en.implement(id)

	remote := en.onGitHub("greeting.txt", "edited on GitHub\n")
	path := en.commitLocally(id, "greeting.txt", "edited by the worker\n")
	local := output(t, path, "rev-parse", "HEAD")

	_, err := en.app.Tools.Publisher.Publish(context.Background(), id, "again")
	var conflict *gitx.ConflictError
	if !errors.As(err, &conflict) || conflict.Remote != remote || len(conflict.Files) != 1 || conflict.Files[0] != "greeting.txt" {
		t.Fatalf("a conflict names the remote commit and the file: %v", err)
	}
	if gh.head(greetingBranch) != remote {
		t.Fatal("something was pushed over the conflicting commit")
	}
	if output(t, path, "rev-parse", "HEAD") != local || output(t, path, "status", "--porcelain") != "" {
		t.Fatal("the worktree was not restored to the worker's commits")
	}
	if !strings.Contains(dispatch.ConflictMessage(conflict), "git rebase "+remote) {
		t.Fatalf("the worker is told what to rebase onto: %s", dispatch.ConflictMessage(conflict))
	}
	// The remote commit is available offline, so the worker can finish the rebase.
	if output(t, path, "cat-file", "-t", remote) != "commit" {
		t.Fatal("the remote commit was not fetched")
	}
}

// A rework after failing checks starts from the pull request branch as it is on GitHub, and the
// worker's next commit lands on top of the commit added there.
func TestReworkStartsFromTheUpdatedPullRequestBranch(t *testing.T) {
	identity(t)
	en := setup(t)
	gh := withGitHub(en, true, false)
	id := en.started(1, "Fast Track")
	en.implement(id)

	remote := en.onGitHub("suggestion.txt", "applied on GitHub\n")
	gh.checks = []ghcli.Check{{Name: "build", State: "failure"}}
	en.worker([]string{"claim\t{}", "submit\t{\"summary\":\"Fixed the build\"}"},
		map[string]string{"FAKE_CLAUDE_TOUCH": "fix.txt", "FAKE_CLAUDE_COMMIT": "1"})
	en.dispatch() // the gate fails, the ticket goes back to implement, and the worker runs

	if ev := en.events(id, "branch_synced"); len(ev) != 1 || !strings.Contains(ev[0], "fast_forward") ||
		!strings.Contains(ev[0], "before the worker started") {
		t.Fatalf("the worktree caught up before the worker started: %v %+v", ev, en.ticket(id))
	}
	head := gh.head(greetingBranch)
	if head == remote || !isAncestor(t, en.dir+"/remote.git", remote, head) {
		t.Fatalf("the rework was pushed on top of the commit from GitHub: %+v", en.ticket(id))
	}
	if s := en.ticket(id); s.Phase != "ci" {
		t.Fatalf("the rework was submitted and published: %+v", s)
	}
}

// Leftover changes from an earlier run stop the worktree from being updated; the brief says so and
// the worker's submit is refused with instructions instead of failing the phase.
func TestDirtyReworkIsToldToRebase(t *testing.T) {
	identity(t)
	en := setup(t)
	gh := withGitHub(en, true, false)
	id := en.started(1, "Fast Track")
	en.implement(id)

	remote := en.onGitHub("greeting.txt", "edited on GitHub\n")
	var path string
	en.row(`SELECT path FROM ticket_worktrees WHERE ticket_id::text = $1 AND removed_at IS NULL`, &path, id)
	if err := os.WriteFile(filepath.Join(path, "greeting.txt"), []byte("left over\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gh.checks = []ghcli.Check{{Name: "build", State: "failure"}}
	args, mcpLog, _ := en.worker([]string{"claim\t{}", "submit\t{\"summary\":\"Fixed the build\"}"},
		map[string]string{"FAKE_CLAUDE_TOUCH": "greeting.txt", "FAKE_CLAUDE_COMMIT": "1"})
	en.dispatch()

	if !strings.Contains(read(t, args), "git rebase "+remote) {
		t.Fatalf("the brief tells the worker to rebase:\n%s", read(t, args))
	}
	if !strings.Contains(read(t, mcpLog), "conflict with yours in greeting.txt") {
		t.Fatalf("submit hands the conflict to the worker:\n%s", read(t, mcpLog))
	}
	if gh.head(greetingBranch) != remote {
		t.Fatal("something was pushed over the commit from GitHub")
	}
	if s := en.ticket(id); strings.Contains(s.Reason, "push") {
		t.Fatalf("the phase was not failed as a push error: %+v", s)
	}
}
