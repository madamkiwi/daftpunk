// Package gitx manages the git worktrees Daftpunk runs agents in.
//
// A worktree is cut from the operator's own checkout at <code root>/<repo> when that checkout's
// origin is the same GitHub repository, otherwise from a managed clone under the data directory.
// Worktrees live at <code root>/<repo>-worktrees/<name>. Beside each one Daftpunk writes an
// ownership file (<name>.daftpunk-owned). Remove deletes a worktree only when that file exists
// and the worktree is clean; dirty or unknown directories are always preserved.
package gitx

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const ownerSuffix = ".daftpunk-owned"

type Manager struct {
	GitBin   string
	GhBin    string
	CodeRoot string // where the operator's own checkouts live
	DataDir  string // managed clones go under <DataDir>/clones
	// ServerDir is the server's own checkout. Worktrees are never created inside it.
	ServerDir string
	// Remote returns the address to fetch owner/repo from. Nil means GitHub over HTTPS; tests
	// point it at a local bare repository.
	Remote func(owner, repo string) string
}

func (m *Manager) remote(owner, repo string) string {
	if m.Remote != nil {
		return m.Remote(owner, repo)
	}
	return httpsURL(owner, repo)
}

type Owned struct {
	Owner     string    `json:"owner"`
	Purpose   string    `json:"purpose"`
	Source    string    `json:"source"`
	Commit    string    `json:"commit"`
	Branch    string    `json:"branch,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type Worktree struct {
	Path   string
	Source string // repository the worktree was cut from
}

func httpsURL(owner, repo string) string {
	return fmt.Sprintf("https://github.com/%s/%s.git", owner, repo)
}

func (m *Manager) git(ctx context.Context, dir string, args ...string) (string, error) {
	return m.runGit(ctx, dir, nil, args...)
}

// gitNetwork runs a git command that talks to GitHub. Credentials come only from gh: the
// operator's other credential helpers are cleared for this one command, through environment
// configuration, so nothing is written to any git config file.
func (m *Manager) gitNetwork(ctx context.Context, dir string, args ...string) (string, error) {
	gh := m.GhBin
	if gh == "" {
		gh = "gh"
	}
	env := []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=",
		"GIT_CONFIG_KEY_1=credential.helper", "GIT_CONFIG_VALUE_1=!" + gh + " auth git-credential",
	}
	return m.runGit(ctx, dir, env, args...)
}

func (m *Manager) runGit(ctx context.Context, dir string, extraEnv []string, args ...string) (string, error) {
	bin := m.GitBin
	if bin == "" {
		bin = "git"
	}
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := exec.CommandContext(ctx, bin, full...)
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), extraEnv...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

var remoteRe = regexp.MustCompile(`github\.com[:/]([^/]+)/([^/]+?)(?:\.git)?/?$`)

func remoteMatches(remote, owner, repo string) bool {
	m := remoteRe.FindStringSubmatch(strings.TrimSpace(remote))
	return m != nil && strings.EqualFold(m[1], owner) && strings.EqualFold(m[2], repo)
}

// Source returns a local repository for owner/repo: the operator's checkout when its origin
// matches, otherwise a managed clone (created on first use through gh).
func (m *Manager) Source(ctx context.Context, owner, repo string) (string, error) {
	own := filepath.Join(m.CodeRoot, repo)
	if st, err := os.Stat(own); err == nil && st.IsDir() {
		if remote, err := m.git(ctx, own, "remote", "get-url", "origin"); err == nil && remoteMatches(remote, owner, repo) {
			return own, nil
		}
	}
	clone := filepath.Join(m.DataDir, "clones", owner, repo)
	if _, err := os.Stat(filepath.Join(clone, ".git")); err == nil {
		return clone, nil
	}
	if err := os.MkdirAll(filepath.Dir(clone), 0o755); err != nil {
		return "", err
	}
	// Clone over HTTPS with gh's own sign-in as the credential source, so a managed clone never
	// depends on the operator's SSH keys or on gh's git protocol setting.
	if _, err := m.gitNetwork(ctx, "", "clone", "--filter=blob:none", "--no-checkout", m.remote(owner, repo), clone); err != nil {
		return "", fmt.Errorf("clone %s/%s: %w", owner, repo, err)
	}
	return clone, nil
}

func randomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// AddDetached fetches a pull request head and checks out commit in a new detached worktree
// named <prefix>-<random>. The ownership file is written before the worktree exists, so a crash
// in between leaves a directory Daftpunk is allowed to clean.
func (m *Manager) AddDetached(ctx context.Context, owner, repo string, prNumber int, commit, prefix, purpose string) (*Worktree, error) {
	src, err := m.Source(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	// Fetch the pull request ref; if the commit is still missing (head moved), fetch it directly.
	// Fetches name the HTTPS address rather than origin, for the same reason as the clone: the
	// operator's checkout may have an SSH origin that this process cannot use.
	if _, err := m.gitNetwork(ctx, src, "fetch", "--no-tags", m.remote(owner, repo), fmt.Sprintf("refs/pull/%d/head", prNumber)); err != nil {
		return nil, err
	}
	if _, err := m.git(ctx, src, "cat-file", "-e", commit+"^{commit}"); err != nil {
		if _, err := m.gitNetwork(ctx, src, "fetch", "--no-tags", m.remote(owner, repo), commit); err != nil {
			return nil, err
		}
	}

	parent := filepath.Join(m.CodeRoot, repo+"-worktrees")
	path := filepath.Join(parent, prefix+"-"+randomSuffix())
	if err := m.guard(path); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	owned, _ := json.MarshalIndent(Owned{Owner: "daftpunk", Purpose: purpose, Source: src, Commit: commit, CreatedAt: time.Now().UTC()}, "", "  ")
	if err := os.WriteFile(path+ownerSuffix, owned, 0o644); err != nil {
		return nil, err
	}
	if _, err := m.git(ctx, src, "worktree", "add", "--detach", path, commit); err != nil {
		_ = os.Remove(path + ownerSuffix)
		return nil, err
	}
	return &Worktree{Path: path, Source: src}, nil
}

// guard refuses a worktree path inside the server's own checkout.
func (m *Manager) guard(path string) error {
	if m.ServerDir == "" {
		return nil
	}
	abs, _ := filepath.Abs(path)
	srv, _ := filepath.Abs(m.ServerDir)
	if abs == srv || strings.HasPrefix(abs, srv+string(filepath.Separator)) {
		return fmt.Errorf("refusing to create a worktree inside the server's own checkout (%s)", srv)
	}
	return nil
}

var ErrNotOwned = errors.New("worktree is not owned by daftpunk; preserved")
var ErrDirty = errors.New("worktree has uncommitted changes; preserved")

// Remove deletes a worktree only if Daftpunk owns it and it is clean.
func (m *Manager) Remove(ctx context.Context, wt *Worktree) error {
	if wt == nil {
		return nil
	}
	if _, err := os.Stat(wt.Path + ownerSuffix); err != nil {
		return ErrNotOwned
	}
	if _, err := os.Stat(wt.Path); errors.Is(err, os.ErrNotExist) {
		return os.Remove(wt.Path + ownerSuffix)
	}
	status, err := m.git(ctx, wt.Path, "status", "--porcelain")
	if err != nil {
		return fmt.Errorf("check worktree before removing: %w", err)
	}
	if status != "" {
		return ErrDirty
	}
	if _, err := m.git(ctx, wt.Source, "worktree", "remove", wt.Path); err != nil {
		return err
	}
	return os.Remove(wt.Path + ownerSuffix)
}
