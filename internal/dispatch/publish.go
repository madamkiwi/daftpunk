package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/gitx"
	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// GitHub is what delivery needs from GitHub. ghcli.Client implements it; tests use a fake.
type GitHub interface {
	FindOpenPR(ctx context.Context, owner, repo, branch string) (*ghcli.PullRequest, error)
	CreatePR(ctx context.Context, owner, repo, head, base, title, body string) (*ghcli.PullRequest, error)
	GetPR(ctx context.Context, owner, repo string, number int) (*ghcli.PullRequest, error)
	Checks(ctx context.Context, owner, repo, sha string) ([]ghcli.Check, error)
	RequiredChecks(ctx context.Context, owner, repo, branch string) ([]string, error)
	RerunFailedJobs(ctx context.Context, owner, repo string, runID int64) error
	UpdateBranch(ctx context.Context, owner, repo string, number int, expectedHead string) error
	MergePR(ctx context.Context, owner, repo string, number int, sha, title string) error
	ReviewThreads(ctx context.Context, owner, repo string, number int) ([]ghcli.ReviewThread, error)
}

// Publisher pushes a ticket branch and finds or opens its pull request. Every step is safe to
// repeat (design rule R9): the push is a fast-forward, and an open pull request for the branch is
// found and reused before one is created.
type Publisher struct {
	Pool   *pgxpool.Pool
	Git    *gitx.Manager
	GitHub GitHub
}

// Published is the ticket's pull request after publishing.
type Published struct {
	Number int    `json:"number"`
	URL    string `json:"url"`
	Head   string `json:"head"`
}

// PublishError is a publishing step that failed. Unknown means GitHub may have acted, so the
// step must not be repeated automatically.
type PublishError struct {
	Step    string
	Unknown bool
	Err     error
}

func (e *PublishError) Error() string {
	if e.Unknown {
		return fmt.Sprintf("%s: the outcome is unknown, so it was not repeated; check GitHub, then retry the phase: %v", e.Step, e.Err)
	}
	return fmt.Sprintf("%s failed: %v", e.Step, e.Err)
}

func (p *Publisher) Publish(ctx context.Context, ticketID, summary string) (Published, error) {
	var owner, repo, title, path, source, branch, base string
	var number int
	err := p.Pool.QueryRow(ctx, `SELECT t.repo_owner, t.repo_name, coalesce(t.issue_number, 0), t.title, w.path, w.source, w.branch, w.base
		FROM tickets t JOIN ticket_worktrees w ON w.ticket_id = t.id AND w.removed_at IS NULL WHERE t.id::text = $1`, ticketID).
		Scan(&owner, &repo, &number, &title, &path, &source, &branch, &base)
	if err != nil {
		return Published{}, fmt.Errorf("find the ticket's worktree: %w", err)
	}
	rec := func(kind string, detail map[string]any) {
		_ = tickets.Record(context.WithoutCancel(ctx), p.Pool, ticketID, kind, "", "", tickets.SourceDispatcher, detail)
	}
	// The pull request branch may have moved on GitHub since the worker started: a suggestion
	// applied, the "Update branch" button, a teammate's commit. Bring those in first, the way
	// git pull --rebase would, so the push stays a fast-forward and nothing on GitHub is lost.
	// A push refused because the remote moved again in between gets one more sync.
	var head string
	for try := 0; ; try++ {
		if err := p.sync(ctx, ticketID, path, owner, repo, branch, rec); err != nil {
			return Published{}, err
		}
		if head, err = p.Git.Head(ctx, path); err != nil {
			return Published{}, err
		}
		// A refused push changed nothing on the remote, so it is safe to report and retry by hand.
		err = p.Git.Push(ctx, source, owner, repo, branch)
		if err == nil {
			break
		}
		if try == 0 && gitx.Rejected(err) {
			continue
		}
		return Published{}, &PublishError{Step: "push " + branch, Err: err}
	}
	rec("pushed", map[string]any{"branch": branch, "head": head})

	pr, err := p.GitHub.FindOpenPR(ctx, owner, repo, branch)
	if err != nil {
		return Published{}, &PublishError{Step: "look for the pull request", Err: err}
	}
	if pr == nil {
		body := strings.TrimSpace(summary) + "\n\n" + closingLine(owner, repo, number) +
			"\n\n<!-- daftpunk:ticket:" + ticketID + " -->"
		pr, err = p.GitHub.CreatePR(ctx, owner, repo, branch, base, title, body)
		if err != nil && ghcli.Rejected(err) && strings.Contains(strings.ToLower(err.Error()), "already exists") {
			// Already done counts as success: find the one that exists.
			pr, err = p.GitHub.FindOpenPR(ctx, owner, repo, branch)
			if err == nil && pr == nil {
				err = errors.New("GitHub says a pull request exists but none is open for the branch")
			}
		}
		if err != nil {
			pe := &PublishError{Step: "open the pull request", Err: err, Unknown: !ghcli.Rejected(err)}
			rec("publish_failed", map[string]any{"step": pe.Step, "unknown": pe.Unknown, "error": clip(err.Error(), 500)})
			return Published{}, pe
		}
		rec("pull_request_opened", map[string]any{"number": pr.Number, "url": pr.HTMLURL})
	}
	if _, err := p.Pool.Exec(ctx, `UPDATE tickets SET pr_number = $2, pr_url = $3, pr_head_sha = $4, updated_at = now()
		WHERE id::text = $1`, ticketID, pr.Number, pr.HTMLURL, head); err != nil {
		return Published{}, err
	}
	return Published{Number: pr.Number, URL: pr.HTMLURL, Head: head}, nil
}

// sync brings the ticket branch up to date with its remote copy and records what it did. A
// conflict comes back as a *gitx.ConflictError for the caller to hand to the worker.
func (p *Publisher) sync(ctx context.Context, ticketID, path, owner, repo, branch string, rec func(string, map[string]any)) error {
	res, err := p.Git.SyncBranch(ctx, path, owner, repo, branch)
	var conflict *gitx.ConflictError
	switch {
	case errors.As(err, &conflict):
		rec("branch_sync_conflict", map[string]any{"branch": branch, "remote": conflict.Remote, "files": conflict.Files})
		return conflict
	case err != nil:
		return &PublishError{Step: "bring in new commits from the remote branch " + branch, Err: err}
	}
	if res.Action != "none" {
		rec("branch_synced", map[string]any{"branch": branch, "remote": res.Remote, "action": res.Action, "incoming": res.Incoming})
	}
	return nil
}

// ConflictMessage tells a worker how to finish a sync that conflicted. The remote commit is
// already fetched, so the worker needs no network access.
func ConflictMessage(c *gitx.ConflictError) string {
	return fmt.Sprintf("The pull request branch on GitHub has new commits (someone pushed, applied a suggestion, or updated the branch) that conflict with yours in %s. "+
		"They are already fetched as commit %s. Run git rebase %s in your working copy (git merge %s if your commits include a merge), "+
		"resolve the conflicts keeping both sides' intent, run the tests, commit, then submit again. Never discard the commits from GitHub.",
		strings.Join(nonEmpty(c.Files, "the files git reports"), ", "), c.Remote, c.Remote, c.Remote)
}

func nonEmpty(s []string, fallback string) []string {
	if len(s) == 0 {
		return []string{fallback}
	}
	return s
}

// closingLine links the pull request to its issue with a closing keyword.
func closingLine(owner, repo string, number int) string {
	if number <= 0 {
		return ""
	}
	return fmt.Sprintf("Closes %s/%s#%d", owner, repo, number)
}
