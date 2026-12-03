package gitx_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/madamkiwi/daftpunk/internal/gitx"
	"github.com/madamkiwi/daftpunk/internal/testutil"
)

func manager(t *testing.T) *gitx.Manager {
	t.Setenv("FAKE_GH_DIR", t.TempDir())
	root := t.TempDir()
	return &gitx.Manager{
		GitBin: filepath.Join(testutil.FakeBin(), "git"), GhBin: filepath.Join(testutil.FakeBin(), "gh"),
		CodeRoot: filepath.Join(root, "code"), DataDir: filepath.Join(root, "data"), ServerDir: filepath.Join(root, "server"),
	}
}

func TestOwnedCleanWorktreeIsRemoved(t *testing.T) {
	m := manager(t)
	wt, err := m.AddDetached(context.Background(), "acme", "widgets", 7, "abc", "review-7", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(wt.Path, filepath.Join(m.CodeRoot, "widgets-worktrees", "review-7-")) {
		t.Fatalf("path: %s", wt.Path)
	}
	if _, err := os.Stat(wt.Path + ".daftpunk-owned"); err != nil {
		t.Fatal("ownership file missing")
	}
	if err := m.Remove(context.Background(), wt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("clean owned worktree not removed")
	}
}

func TestDirtyOrUnownedWorktreeIsPreserved(t *testing.T) {
	m := manager(t)
	ctx := context.Background()
	wt, err := m.AddDetached(ctx, "acme", "widgets", 7, "abc", "review-7", "test")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(wt.Path, ".dirty"), []byte("x"), 0o644)
	if err := m.Remove(ctx, wt); !errors.Is(err, gitx.ErrDirty) {
		t.Fatalf("dirty worktree: %v", err)
	}
	if _, err := os.Stat(wt.Path); err != nil {
		t.Fatal("dirty worktree was deleted")
	}

	unknown := &gitx.Worktree{Path: filepath.Join(m.CodeRoot, "widgets-worktrees", "someone-elses"), Source: wt.Source}
	_ = os.MkdirAll(unknown.Path, 0o755)
	if err := m.Remove(ctx, unknown); !errors.Is(err, gitx.ErrNotOwned) {
		t.Fatalf("unowned worktree: %v", err)
	}
	if _, err := os.Stat(unknown.Path); err != nil {
		t.Fatal("unowned directory was deleted")
	}
}

func TestOperatorCheckoutUsedOnlyWhenOriginMatches(t *testing.T) {
	m := manager(t)
	ctx := context.Background()
	own := filepath.Join(m.CodeRoot, "widgets")
	_ = os.MkdirAll(own, 0o755)

	t.Setenv("FAKE_GIT_REMOTE", "git@github.com:acme/widgets.git")
	if src, err := m.Source(ctx, "acme", "widgets"); err != nil || src != own {
		t.Fatalf("matching origin should use the operator's checkout: %s %v", src, err)
	}
	t.Setenv("FAKE_GIT_REMOTE", "git@github.com:someone/widgets.git")
	src, err := m.Source(ctx, "acme", "widgets")
	if err != nil || src != filepath.Join(m.DataDir, "clones", "acme", "widgets") {
		t.Fatalf("foreign origin should use a managed clone: %s %v", src, err)
	}
}

func TestNeverInsideServerCheckout(t *testing.T) {
	m := manager(t)
	m.ServerDir = m.CodeRoot // pretend the server runs from the code root
	m.CodeRoot = filepath.Join(m.ServerDir, "nested")
	if _, err := m.AddDetached(context.Background(), "acme", "widgets", 7, "abc", "review-7", "t"); err == nil {
		t.Fatal("created a worktree inside the server's checkout")
	}
}
