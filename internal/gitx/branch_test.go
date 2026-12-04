package gitx_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/gitx"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(testutil.RealGit(t), args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// BareRemote creates a bare repository with one commit on main, for tests.
func bareRemote(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	seed := filepath.Join(root, "seed")
	bare := filepath.Join(root, "remote.git")
	run(t, root, "init", "-q", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, seed, "add", ".")
	run(t, seed, "commit", "-q", "-m", "first")
	run(t, root, "clone", "-q", "--bare", seed, bare)
	return bare
}

func TestBranchName(t *testing.T) {
	if got := gitx.BranchName(12, "Fix the Login page: 500 error!"); got != "12-fix-the-login-page-500-error" {
		t.Fatalf("got %s", got)
	}
	if got := gitx.BranchName(3, "!!!"); got != "3-ticket" {
		t.Fatalf("got %s", got)
	}
}

// Design rule R5: removing a ticket worktree deletes its branch only when nothing on it is
// unpushed, and an existing branch is never taken over.
func TestBranchWorktreeLifecycle(t *testing.T) {
	ctx := context.Background()
	bare := bareRemote(t)
	root := t.TempDir()
	m := &gitx.Manager{GitBin: testutil.RealGit(t), CodeRoot: filepath.Join(root, "code"), DataDir: filepath.Join(root, "data"),
		Remote: func(string, string) string { return bare }}

	if b, err := m.DefaultBranch(ctx, "acme", "widgets"); err != nil || b != "main" {
		t.Fatalf("default branch: %q %v", b, err)
	}

	// A clean worktree with no new commits: the worktree and the branch both go.
	wt, err := m.AddBranch(ctx, "acme", "widgets", "main", "7-thing", "ticket 7")
	if err != nil {
		t.Fatal(err)
	}
	if wt.Branch != "7-thing" || !wt.CreatedBranch || !strings.HasPrefix(filepath.Base(wt.Path), "7-thing-") {
		t.Fatalf("worktree: %+v", wt)
	}
	if kept, err := m.RemoveBranch(ctx, wt); err != nil || kept != "" {
		t.Fatalf("clean removal: %q %v", kept, err)
	}
	if _, err := os.Stat(wt.Path); !os.IsNotExist(err) {
		t.Fatal("the worktree should be gone")
	}

	// A worktree with an unpushed commit: the worktree goes, the branch stays.
	wt2, err := m.AddBranch(ctx, "acme", "widgets", "main", "8-other", "ticket 8")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt2.Path, "new.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A dirty worktree is preserved.
	if kept, err := m.RemoveBranch(ctx, wt2); err == nil || !strings.Contains(kept, "uncommitted") {
		t.Fatalf("a dirty worktree must be kept: %q %v", kept, err)
	}
	run(t, wt2.Path, "add", ".")
	run(t, wt2.Path, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "work")
	kept, err := m.RemoveBranch(ctx, wt2)
	if err != nil || !strings.Contains(kept, "1 unpushed commit") {
		t.Fatalf("unpushed work keeps the branch: %q %v", kept, err)
	}
	if out := run(t, wt2.Source, "branch", "--list", "8-other"); !strings.Contains(out, "8-other") {
		t.Fatal("the branch with unpushed work was deleted")
	}

	// The next attempt for the same ticket does not take over the kept branch.
	wt3, err := m.AddBranch(ctx, "acme", "widgets", "main", "8-other", "ticket 8 again")
	if err != nil {
		t.Fatal(err)
	}
	if wt3.Branch == "8-other" || !strings.HasPrefix(wt3.Branch, "8-other-") {
		t.Fatalf("an existing branch was taken over: %s", wt3.Branch)
	}
}

func commitFile(t *testing.T, dir, file, content, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, dir, "add", ".")
	run(t, dir, "commit", "-q", "-m", msg)
}

// SyncBranch is git pull --rebase for a ticket branch: it keeps every remote commit, replays local
// ones on top, merges instead when a rebase would flatten a merge, and undoes itself on a conflict.
func TestSyncBranch(t *testing.T) {
	ctx := context.Background()
	for _, k := range []string{"GIT_AUTHOR_NAME", "GIT_COMMITTER_NAME"} {
		t.Setenv(k, "t")
	}
	for _, k := range []string{"GIT_AUTHOR_EMAIL", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(k, "t@example.com")
	}
	bare := bareRemote(t)
	root := t.TempDir()
	m := &gitx.Manager{GitBin: testutil.RealGit(t), CodeRoot: filepath.Join(root, "code"), DataDir: filepath.Join(root, "data"),
		Remote: func(string, string) string { return bare }}
	wt, err := m.AddBranch(ctx, "acme", "widgets", "main", "9-sync", "ticket 9")
	if err != nil {
		t.Fatal(err)
	}
	sync := func() (gitx.SyncResult, error) { return m.SyncBranch(ctx, wt.Path, "acme", "widgets", wt.Branch) }

	if res, err := sync(); err != nil || res.Action != "none" || res.Remote != "" {
		t.Fatalf("a branch not on the remote yet: %+v %v", res, err)
	}
	commitFile(t, wt.Path, "a.txt", "a\n", "local a")
	if err := m.Push(ctx, wt.Source, "acme", "widgets", wt.Branch); err != nil {
		t.Fatal(err)
	}
	if n, _ := m.CommitsAhead(ctx, wt.Source, wt.Branch, wt.BaseCommit); n != 1 {
		t.Fatalf("pushed work still counts as the ticket's work: %d", n)
	}
	if n, _ := m.Unpushed(ctx, wt.Source, wt.Branch, wt.BaseCommit); n != 0 {
		t.Fatalf("nothing is unpushed after a push: %d", n)
	}

	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	run(t, root, "clone", "-q", "--branch", wt.Branch, bare, elsewhere)
	push := func(file, content string) {
		commitFile(t, elsewhere, file, content, "remote "+file)
		run(t, elsewhere, "push", "-q", "origin", wt.Branch)
	}

	// Only the remote moved: fast-forward.
	push("b.txt", "b\n")
	if res, err := sync(); err != nil || res.Action != "fast_forward" || res.Incoming != 1 {
		t.Fatalf("fast-forward: %+v %v", res, err)
	}
	// Both moved: rebase, then a plain push works.
	push("c.txt", "c\n")
	commitFile(t, wt.Path, "d.txt", "d\n", "local d")
	if res, err := sync(); err != nil || res.Action != "rebase" {
		t.Fatalf("rebase: %+v %v", res, err)
	}
	if err := m.Push(ctx, wt.Source, "acme", "widgets", wt.Branch); err != nil {
		t.Fatalf("the push after a rebase is a fast-forward: %v", err)
	}
	run(t, elsewhere, "pull", "-q", "--ff-only")

	// Uncommitted changes are never touched.
	push("e.txt", "e\n")
	if err := os.WriteFile(filepath.Join(wt.Path, "wip.txt"), []byte("wip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := sync(); !errors.Is(err, gitx.ErrSyncDirty) {
		t.Fatalf("a dirty worktree is left alone: %v", err)
	}
	if err := os.Remove(filepath.Join(wt.Path, "wip.txt")); err != nil {
		t.Fatal(err)
	}

	// A conflict is undone, leaving the local commits and the fetched remote commit.
	push("a.txt", "remote a\n")
	commitFile(t, wt.Path, "a.txt", "local a again\n", "local a again")
	before := run(t, wt.Path, "rev-parse", "HEAD")
	_, err = sync()
	var conflict *gitx.ConflictError
	if !errors.As(err, &conflict) || len(conflict.Files) != 1 || conflict.Files[0] != "a.txt" {
		t.Fatalf("conflict: %v", err)
	}
	if run(t, wt.Path, "rev-parse", "HEAD") != before || run(t, wt.Path, "status", "--porcelain") != "" {
		t.Fatal("the worktree was not restored after the conflict")
	}
	run(t, wt.Path, "reset", "-q", "--hard", conflict.Remote)

	// Local commits that include a merge are merged with the remote, not flattened.
	run(t, wt.Path, "checkout", "-q", "-b", "side", "HEAD~1")
	commitFile(t, wt.Path, "side.txt", "side\n", "side")
	run(t, wt.Path, "checkout", "-q", wt.Branch)
	run(t, wt.Path, "merge", "-q", "--no-ff", "--no-edit", "side")
	push("f.txt", "f\n")
	if res, err := sync(); err != nil || res.Action != "merge" {
		t.Fatalf("merge: %+v %v", res, err)
	}
	if err := m.Push(ctx, wt.Source, "acme", "widgets", wt.Branch); err != nil {
		t.Fatalf("the push after a merge is a fast-forward: %v", err)
	}
}
