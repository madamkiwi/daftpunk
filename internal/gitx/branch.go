package gitx

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// BranchWorktree is a ticket worktree on its own branch.
type BranchWorktree struct {
	Worktree
	Branch string
	Base   string
	// BaseCommit is the freshly fetched base the branch was cut from.
	BaseCommit string
	// CreatedBranch is true when daftpunk created the branch, so it may delete it later.
	CreatedBranch bool
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

// BranchName is <issue-number>-<title-slug>, with the slug cut to a readable length.
func BranchName(number int, title string) string {
	slug := strings.Trim(slugRe.ReplaceAllString(strings.ToLower(title), "-"), "-")
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	if slug == "" {
		slug = "ticket"
	}
	return fmt.Sprintf("%d-%s", number, slug)
}

// DefaultBranch asks the remote which branch HEAD points at.
func (m *Manager) DefaultBranch(ctx context.Context, owner, repo string) (string, error) {
	out, err := m.gitNetwork(ctx, "", "ls-remote", "--symref", m.remote(owner, repo), "HEAD")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "ref: refs/heads/") {
			ref := strings.TrimPrefix(line, "ref: refs/heads/")
			if i := strings.IndexAny(ref, "\t "); i >= 0 {
				ref = ref[:i]
			}
			return ref, nil
		}
	}
	return "", fmt.Errorf("could not tell the default branch of %s/%s", owner, repo)
}

// AddBranch creates a worktree for a ticket on a new branch cut from a freshly fetched base, never
// from the local checkout's HEAD. A branch that already exists is never taken over: daftpunk
// picks a new name with a random suffix instead (design rule R5).
func (m *Manager) AddBranch(ctx context.Context, owner, repo, base, branch, purpose string) (*BranchWorktree, error) {
	src, err := m.Source(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	if _, err := m.gitNetwork(ctx, src, "fetch", "--no-tags", m.remote(owner, repo), "refs/heads/"+base); err != nil {
		return nil, fmt.Errorf("fetch %s: %w", base, err)
	}
	commit, err := m.git(ctx, src, "rev-parse", "FETCH_HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	if _, err := m.git(ctx, src, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
		branch = branch + "-" + randomSuffix()
	}

	parent := filepath.Join(m.CodeRoot, repo+"-worktrees")
	path := filepath.Join(parent, branch+"-"+randomSuffix())
	if err := m.guard(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	owned, _ := json.MarshalIndent(Owned{Owner: "daftpunk", Purpose: purpose, Source: src, Commit: commit, Branch: branch,
		CreatedAt: time.Now().UTC()}, "", "  ")
	if err := os.WriteFile(path+ownerSuffix, owned, 0o644); err != nil {
		return nil, err
	}
	if _, err := m.git(ctx, src, "worktree", "add", "-b", branch, path, commit); err != nil {
		_ = os.Remove(path + ownerSuffix)
		return nil, err
	}
	return &BranchWorktree{Worktree: Worktree{Path: path, Source: src}, Branch: branch, Base: base, BaseCommit: commit,
		CreatedBranch: true}, nil
}

// Clean reports whether a worktree has no uncommitted changes.
func (m *Manager) Clean(ctx context.Context, path string) (bool, error) {
	out, err := m.git(ctx, path, "status", "--porcelain")
	return out == "", err
}

// Head returns the commit a worktree is on.
func (m *Manager) Head(ctx context.Context, path string) (string, error) {
	return m.git(ctx, path, "rev-parse", "HEAD")
}

// CommitsAhead counts the commits on branch that its base commit does not have: the ticket's work,
// whether or not it has been pushed yet.
func (m *Manager) CommitsAhead(ctx context.Context, src, branch, baseCommit string) (int, error) {
	return m.count(ctx, src, branch, "--not", baseCommit)
}

// Unpushed counts the commits on branch that are on neither its base commit, daftpunk's last
// known copy of the remote branch, nor any remote-tracking branch.
func (m *Manager) Unpushed(ctx context.Context, src, branch, baseCommit string) (int, error) {
	args := []string{branch, "--not", baseCommit, "--remotes"}
	if _, err := m.git(ctx, src, "rev-parse", "--verify", "--quiet", RemoteRef(branch)); err == nil {
		args = append(args, RemoteRef(branch))
	}
	return m.count(ctx, src, args...)
}

// RemoveBranch removes a ticket worktree under the usual rules (owned and clean, otherwise
// preserved), then deletes its branch only when daftpunk created it and nothing on it is
// unpushed (design rule R5). It returns why anything was kept.
func (m *Manager) RemoveBranch(ctx context.Context, wt *BranchWorktree) (kept string, err error) {
	if err := m.Remove(ctx, &wt.Worktree); err != nil {
		return err.Error(), err
	}
	if !wt.CreatedBranch {
		return "the branch was not created by daftpunk", nil
	}
	ahead, err := m.Unpushed(ctx, wt.Source, wt.Branch, wt.BaseCommit)
	if err != nil {
		return "could not count unpushed commits, so the branch was kept", nil
	}
	if ahead > 0 {
		return fmt.Sprintf("the branch has %d unpushed %s, so it was kept", ahead, plural(ahead, "commit", "commits")), nil
	}
	if _, err := m.git(ctx, wt.Source, "branch", "-D", wt.Branch); err != nil {
		return "", err
	}
	return "", nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// Push sends a ticket branch to the remote. It runs in the server's process with gh as the only
// credential source, never in a worker's environment, which always blocks pushing. It is a plain
// fast-forward push: a branch the remote has moved past is refused, not overwritten. Callers bring
// the branch up to date with SyncBranch first. After a push, RemoteRef records what was pushed.
func (m *Manager) Push(ctx context.Context, src, owner, repo, branch string) error {
	if _, err := m.gitNetwork(ctx, src, "push", "--no-verify", m.remote(owner, repo), "refs/heads/"+branch+":refs/heads/"+branch); err != nil {
		return err
	}
	_, _ = m.git(ctx, src, "update-ref", RemoteRef(branch), "refs/heads/"+branch)
	return nil
}

// Rejected reports whether a push failed because the remote branch has commits the local one
// lacks, which a sync followed by another push can fix.
func Rejected(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "[rejected]") || strings.Contains(s, "fetch first") || strings.Contains(s, "non-fast-forward")
}

// FetchBase fetches the latest base branch into a worktree and returns its commit, so a conflict
// resolver can merge it without network access of its own.
func (m *Manager) FetchBase(ctx context.Context, path, owner, repo, base string) (string, error) {
	if _, err := m.gitNetwork(ctx, path, "fetch", "--no-tags", m.remote(owner, repo), "refs/heads/"+base); err != nil {
		return "", err
	}
	return m.git(ctx, path, "rev-parse", "FETCH_HEAD^{commit}")
}

// AddDetachedBase creates a detached, read-only workspace at a freshly fetched base branch, for
// the planner. It returns the worktree and the commit it is on.
func (m *Manager) AddDetachedBase(ctx context.Context, owner, repo, base, prefix, purpose string) (*Worktree, string, error) {
	src, err := m.Source(ctx, owner, repo)
	if err != nil {
		return nil, "", err
	}
	if _, err := m.gitNetwork(ctx, src, "fetch", "--no-tags", m.remote(owner, repo), "refs/heads/"+base); err != nil {
		return nil, "", fmt.Errorf("fetch %s: %w", base, err)
	}
	commit, err := m.git(ctx, src, "rev-parse", "FETCH_HEAD^{commit}")
	if err != nil {
		return nil, "", err
	}
	parent := filepath.Join(m.CodeRoot, repo+"-worktrees")
	path := filepath.Join(parent, prefix+"-"+randomSuffix())
	if err := m.guard(path); err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, "", err
	}
	owned, _ := json.MarshalIndent(Owned{Owner: "daftpunk", Purpose: purpose, Source: src, Commit: commit, CreatedAt: time.Now().UTC()}, "", "  ")
	if err := os.WriteFile(path+ownerSuffix, owned, 0o644); err != nil {
		return nil, "", err
	}
	if _, err := m.git(ctx, src, "worktree", "add", "--detach", path, commit); err != nil {
		_ = os.Remove(path + ownerSuffix)
		return nil, "", err
	}
	return &Worktree{Path: path, Source: src}, commit, nil
}
