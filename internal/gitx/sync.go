package gitx

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// RemoteRef is where daftpunk keeps its last known copy of a ticket branch on the remote. It is
// updated by every fetch and push, so a worker without network access can still rebase onto it,
// and so unpushed work can be counted against it.
func RemoteRef(branch string) string { return "refs/daftpunk/remote/" + branch }

// SyncResult says what bringing a ticket branch up to date with its remote copy did.
type SyncResult struct {
	// Remote is the remote branch's commit, or empty when the branch is not on the remote yet.
	Remote string
	// Action is "none" (nothing new on the remote), "fast_forward" (the branch had nothing of
	// its own, so it moved to the remote), "rebase" (local commits were replayed on top of the
	// remote), or "merge" (the remote was merged in, because the local commits include a merge
	// that a rebase would flatten).
	Action string
	// Incoming is how many remote commits the branch did not have.
	Incoming int
}

// ConflictError is a sync that could not be finished without a person or a worker resolving
// conflicts. The worktree is left exactly as it was before the sync.
type ConflictError struct {
	Remote string
	Files  []string
	Err    error
}

func (e *ConflictError) Error() string {
	files := "unknown files"
	if len(e.Files) > 0 {
		files = strings.Join(e.Files, ", ")
	}
	return fmt.Sprintf("the remote branch has commits that conflict with the local ones in %s", files)
}

func (e *ConflictError) Unwrap() error { return e.Err }

// ErrSyncDirty is a sync refused because the worktree has uncommitted changes.
var ErrSyncDirty = errors.New("the worktree has uncommitted changes, so it was not updated")

// FetchBranch fetches a ticket branch from the remote into RemoteRef and returns its commit, or an
// empty string when the remote has no such branch.
func (m *Manager) FetchBranch(ctx context.Context, path, owner, repo, branch string) (string, error) {
	out, err := m.gitNetwork(ctx, path, "ls-remote", m.remote(owner, repo), "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(out) == "" {
		return "", nil
	}
	if _, err := m.gitNetwork(ctx, path, "fetch", "--no-tags", m.remote(owner, repo),
		"+refs/heads/"+branch+":"+RemoteRef(branch)); err != nil {
		return "", err
	}
	return m.git(ctx, path, "rev-parse", RemoteRef(branch)+"^{commit}")
}

// SyncBranch brings a ticket worktree up to date with the remote copy of its branch, the way
// "git pull --rebase" would, so that commits added on GitHub (a suggestion applied, the "Update
// branch" button, a teammate's fix) are kept and the next push is a plain fast-forward. It never
// force-pushes and never discards a remote commit. On a conflict it undoes its own attempt and
// returns a *ConflictError, leaving the worktree on the local commits with the remote commit
// already fetched.
func (m *Manager) SyncBranch(ctx context.Context, path, owner, repo, branch string) (SyncResult, error) {
	remote, err := m.FetchBranch(ctx, path, owner, repo, branch)
	if err != nil || remote == "" {
		return SyncResult{Remote: remote, Action: "none"}, err
	}
	res := SyncResult{Remote: remote, Action: "none"}
	if _, err := m.git(ctx, path, "merge-base", "--is-ancestor", remote, "HEAD"); err == nil {
		return res, nil // the local branch already has everything on the remote
	}
	if clean, err := m.Clean(ctx, path); err != nil {
		return res, err
	} else if !clean {
		return res, ErrSyncDirty
	}
	if n, err := m.count(ctx, path, "HEAD.."+remote); err == nil {
		res.Incoming = n
	}
	if _, err := m.git(ctx, path, "merge-base", "--is-ancestor", "HEAD", remote); err == nil {
		res.Action = "fast_forward"
		_, err := m.git(ctx, path, "merge", "--ff-only", "--quiet", remote)
		return res, err
	}

	// Both sides have commits. Replay the local ones on the remote, unless they include a merge
	// (a conflict resolver merging the base, say): a rebase would then replay every base commit
	// that merge brought in, so the remote is merged in instead.
	merges, _ := m.count(ctx, path, "--merges", remote+"..HEAD")
	if merges == 0 {
		res.Action = "rebase"
		if _, err := m.git(ctx, path, "rebase", "--no-verify", "--quiet", remote); err != nil {
			files := m.conflicted(ctx, path)
			_, _ = m.git(ctx, path, "rebase", "--abort")
			return res, &ConflictError{Remote: remote, Files: files, Err: err}
		}
		return res, nil
	}
	res.Action = "merge"
	if _, err := m.git(ctx, path, "merge", "--no-verify", "--no-edit", "--quiet", remote); err != nil {
		files := m.conflicted(ctx, path)
		_, _ = m.git(ctx, path, "merge", "--abort")
		return res, &ConflictError{Remote: remote, Files: files, Err: err}
	}
	return res, nil
}

func (m *Manager) count(ctx context.Context, path string, args ...string) (int, error) {
	out, err := m.git(ctx, path, append([]string{"rev-list", "--count"}, args...)...)
	if err != nil {
		return 0, err
	}
	var n int
	_, err = fmt.Sscanf(out, "%d", &n)
	return n, err
}

func (m *Manager) conflicted(ctx context.Context, path string) []string {
	out, err := m.git(ctx, path, "diff", "--name-only", "--diff-filter=U")
	if err != nil || out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}
