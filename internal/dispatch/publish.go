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
	UpdateBranch(ctx context.Context, owner, repo string, number int, expectedHead string) error
	MergePR(ctx context.Context, owner, repo string, number int, sha, title string) error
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
	head, err := p.Git.Head(ctx, path)
	if err != nil {
		return Published{}, err
	}
	// A refused push changed nothing on the remote, so it is safe to report and retry by hand.
	if err := p.Git.Push(ctx, source, owner, repo, branch); err != nil {
		return Published{}, &PublishError{Step: "push " + branch, Err: err}
	}
	rec := func(kind string, detail map[string]any) {
		_ = tickets.Record(context.WithoutCancel(ctx), p.Pool, ticketID, kind, "", "", tickets.SourceDispatcher, detail)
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

// closingLine links the pull request to its issue with a closing keyword.
func closingLine(owner, repo string, number int) string {
	if number <= 0 {
		return ""
	}
	return fmt.Sprintf("Closes %s/%s#%d", owner, repo, number)
}
