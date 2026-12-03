package gitx_test

import (
	"context"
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
