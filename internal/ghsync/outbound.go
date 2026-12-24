package ghsync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// Writer is the part of the gh client outbound filing uses. Every call but Login,
// FindIssueByMarker, HasIssueComment, and RepoPrivate writes to GitHub under the operator's name.
type Writer interface {
	Login(ctx context.Context) (string, error)
	CreateIssue(ctx context.Context, owner, repo, title, body string) (*ghcli.Issue, error)
	FindIssueByMarker(ctx context.Context, owner, repo, creator, marker string) (*ghcli.Issue, error)
	AddToProject(ctx context.Context, projectID, contentID string) (string, error)
	HasIssueComment(ctx context.Context, owner, repo string, number int, marker string, since time.Time) (bool, error)
	CommentOnIssue(ctx context.Context, owner, repo string, number int, body string) error
	CloseIssue(ctx context.Context, owner, repo string, number int) error
	RepoPrivate(ctx context.Context, owner, repo string) (bool, error)
	EnsureLabel(ctx context.Context, owner, repo, name, color, description string) error
	AddIssueLabel(ctx context.Context, owner, repo string, number int, name string) error
	RemoveIssueLabel(ctx context.Context, owner, repo string, number int, name string) error
}

// NewTicket is a ticket created in daftpunk. Its issue body has four parts: Abstract (the
// objective), Components (the context), Before, and After, followed by the success criteria and
// acceptance test.
type NewTicket struct {
	ProjectID       string
	Repo            string // owner/name; empty uses the project's primary repository
	Title           string
	Objective       string
	Context         string
	Before          string
	After           string
	SuccessCriteria string
	AcceptanceTest  string
	Priority        string
	Type            string
}

// CreateTicket adds a local ticket and queues it for filing. Nothing is written to GitHub until
// github.fileIssues is on.
func (s *Service) CreateTicket(ctx context.Context, in NewTicket) (string, error) {
	in.Title = strings.TrimSpace(in.Title)
	if in.Title == "" {
		return "", &InputError{Msg: "a ticket needs a title"}
	}
	if in.Priority == "" {
		in.Priority = "P2"
	}
	if in.Type == "" {
		in.Type = "task"
	}
	switch in.Priority {
	case "P0", "P1", "P2", "P3":
	default:
		return "", &InputError{Msg: "priority must be P0, P1, P2, or P3"}
	}
	var followed bool
	err := s.Pool.QueryRow(ctx, `SELECT followed FROM projects WHERE id::text = $1`, in.ProjectID).Scan(&followed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !followed {
		return "", &InputError{Msg: "the project is not followed"}
	}
	owner, name, ok := strings.Cut(in.Repo, "/")
	if in.Repo == "" {
		err := s.Pool.QueryRow(ctx, `SELECT repo_owner, repo_name FROM project_repos WHERE project_id::text = $1 AND is_primary`,
			in.ProjectID).Scan(&owner, &name)
		if err != nil {
			return "", &InputError{Msg: "name a repository: the project has no primary repository yet"}
		}
	} else if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", &InputError{Msg: "repo must be owner/name"}
	}
	var id string
	err = s.Pool.QueryRow(ctx, `INSERT INTO tickets (project_id, item_id, kind, repo_owner, repo_name, title, objective, context,
			before_text, after_text, success_criteria, acceptance_test, priority, type, state, file_state)
		VALUES ($1::uuid, 'local-' || gen_random_uuid(), 'local', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 'draft', 'pending')
		RETURNING id::text`, in.ProjectID, owner, name, in.Title, in.Objective, in.Context, in.Before, in.After,
		in.SuccessCriteria, in.AcceptanceTest, in.Priority, in.Type).Scan(&id)
	if err != nil {
		return "", err
	}
	_ = tickets.Record(ctx, s.Pool, id, "created", "", "draft", tickets.SourceOperator, map[string]any{"repo": owner + "/" + name})
	if s.Settings.Get().GitHub.FileIssues {
		s.Nudge()
	}
	return id, nil
}

// RetryFiling queues a ticket whose filing was refused or had an unknown outcome. The next
// attempt looks for the issue by its marker first, so it never files twice.
func (s *Service) RetryFiling(ctx context.Context, id string) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE tickets SET file_state = 'pending', file_error = '', updated_at = now()
		WHERE id::text = $1 AND kind = 'local' AND file_state IN ('rejected', 'unknown')`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return &InputError{Msg: "only a ticket whose filing was refused or had an unknown outcome can be retried"}
	}
	s.Nudge()
	return nil
}

func marker(id string) string { return "<!-- daftpunk:ticket:" + id + " -->" }

func issueBody(objective, components, before, after, criteria, acceptance, id string) string {
	part := func(title, text string) string {
		text = strings.TrimSpace(text)
		if text == "" {
			text = "_Not given._"
		}
		return "## " + title + "\n\n" + text + "\n\n"
	}
	body := part("Abstract", objective) + part("Components", components) + part("Before", before) + part("After", after)
	if strings.TrimSpace(criteria) != "" {
		body += "### Success criteria\n\n" + strings.TrimSpace(criteria) + "\n\n"
	}
	if strings.TrimSpace(acceptance) != "" {
		body += "### Acceptance test\n\n" + strings.TrimSpace(acceptance) + "\n\n"
	}
	return body + marker(id)
}

// FilePending files every pending local ticket when github.fileIssues is on. Each ticket is
// filed in steps that are safe to repeat (design rule R9): find an issue that already carries the
// ticket's marker, otherwise create it, then add it to the project, which GitHub treats as done
// when the issue is already there. A refused write is recorded and not retried; a write with an
// unknown outcome is not repeated until the operator asks.
func (s *Service) FilePending(ctx context.Context) (int, error) {
	if s.Out == nil || !s.Settings.Get().GitHub.FileIssues {
		return 0, nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT t.id::text, t.project_id::text, p.github_id, t.repo_owner, t.repo_name, t.title,
			t.objective, t.context, t.before_text, t.after_text, t.success_criteria, t.acceptance_test
		FROM tickets t JOIN projects p ON p.id = t.project_id
		WHERE t.kind = 'local' AND t.file_state = 'pending' AND p.followed ORDER BY t.created_at`)
	if err != nil {
		return 0, err
	}
	type pending struct{ id, project, projectNode, owner, repo, title, objective, context, before, after, criteria, acceptance string }
	var list []pending
	for rows.Next() {
		var p pending
		if err := rows.Scan(&p.id, &p.project, &p.projectNode, &p.owner, &p.repo, &p.title, &p.objective, &p.context, &p.before,
			&p.after, &p.criteria, &p.acceptance); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, p)
	}
	rows.Close()
	if len(list) == 0 {
		return 0, nil
	}
	login, err := s.Out.Login(ctx)
	if err != nil {
		return 0, fmt.Errorf("find the operator's login: %w", err)
	}
	filed := 0
	for _, p := range list {
		state, msg, issue, item := s.fileOne(ctx, login, p.owner, p.repo, p.projectNode, p.title,
			issueBody(p.objective, p.context, p.before, p.after, p.criteria, p.acceptance, p.id), p.id)
		if state == "pending" {
			// A read failed; nothing was written, so the next pass tries again.
			_, _ = s.Pool.Exec(ctx, `UPDATE tickets SET file_error = $2 WHERE id::text = $1`, p.id, truncate(msg, 500))
			continue
		}
		if state != "filed" {
			_, _ = s.Pool.Exec(ctx, `UPDATE tickets SET file_state = $2, file_error = $3, updated_at = now() WHERE id::text = $1`,
				p.id, state, truncate(msg, 1000))
			if issue != nil {
				_, _ = s.Pool.Exec(ctx, `UPDATE tickets SET issue_number = $2, issue_node_id = $3, url = $4 WHERE id::text = $1`,
					p.id, issue.Number, issue.NodeID, issue.HTMLURL)
			}
			_ = tickets.Record(ctx, s.Pool, p.id, "filing_failed", "", "", tickets.SourceGitHub, map[string]any{"state": state, "reason": truncate(msg, 500)})
			continue
		}
		if err := s.markFiled(ctx, p.id, p.project, issue, item); err != nil {
			return filed, err
		}
		filed++
	}
	return filed, nil
}

func (s *Service) fileOne(ctx context.Context, login, owner, repo, projectNode, title, body, id string) (state, msg string, issue *ghcli.Issue, item string) {
	issue, err := s.Out.FindIssueByMarker(ctx, owner, repo, login, marker(id))
	if err != nil {
		return "pending", "looking for an earlier issue failed: " + err.Error(), nil, ""
	}
	if issue == nil {
		issue, err = s.Out.CreateIssue(ctx, owner, repo, title, body)
		if err != nil {
			if ghcli.Rejected(err) {
				return "rejected", "GitHub refused to file the issue: " + err.Error(), nil, ""
			}
			return "unknown", "filing the issue had an unknown outcome, so it was not repeated; check the repository, then retry: " + err.Error(), nil, ""
		}
	}
	item, err = s.Out.AddToProject(ctx, projectNode, issue.NodeID)
	if err != nil {
		where := fmt.Sprintf("issue #%d was filed, but adding it to the project ", issue.Number)
		if ghcli.Rejected(err) {
			return "rejected", where + "was refused: " + err.Error(), issue, ""
		}
		return "unknown", where + "had an unknown outcome; retry to add it: " + err.Error(), issue, ""
	}
	return "filed", "", issue, item
}

// markFiled turns the local ticket into the issue ticket for its project item. If a sync pass
// already copied that item into a separate row, that newer copy is removed so the ticket keeps
// its history. The Status and issue state seen are set to the new item's, so the next read
// changes nothing it does not need to (design rule R8).
func (s *Service) markFiled(ctx context.Context, id, project string, issue *ghcli.Issue, item string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM tickets WHERE project_id::text = $1 AND item_id = $2 AND id::text <> $3`, project, item, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE tickets SET kind = 'issue', item_id = $2, issue_node_id = $3, issue_number = $4, url = $5,
			issue_state = 'open', issue_state_seen = 'open', status_seen = '', fingerprint = '', file_state = 'filed', file_error = '',
			filed_at = now(), updated_at = now() WHERE id::text = $1`, id, item, issue.NodeID, issue.Number, issue.HTMLURL); err != nil {
		return err
	}
	if err := tickets.Record(ctx, tx, id, "filed", "", "", tickets.SourceGitHub,
		map[string]any{"issue": issue.HTMLURL, "number": issue.Number}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
