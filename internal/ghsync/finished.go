package ghsync

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// finished is a ticket whose workflow finished and whose issue is still open.
type finished struct {
	id, owner, repo, workflow, command, output string
	number                                     int
	event                                      int64
	at                                         time.Time
}

// CloseFinished comments on and closes the issues of tickets whose workflow finished without a pull
// request, when github.closeIssues is on. The engine queues them as it finishes a workflow. A
// workflow that finished while the switch was off is dropped here, so turning the switch on never
// closes older issues. The comment carries a marker that is looked for first, and closing a closed
// issue changes nothing, so a pass that stopped halfway is safe to repeat (design rule R9).
func (s *Service) CloseFinished(ctx context.Context) (int, error) {
	if s.Out == nil {
		return 0, nil
	}
	// A ticket reopened since, or an issue already closed on GitHub, needs nothing either.
	if _, err := s.Pool.Exec(ctx, `UPDATE tickets SET close_state = '' WHERE close_state = 'pending'
		AND NOT ($1 AND state = 'closed' AND workflow_status = 'finished' AND issue_state = 'open' AND removed_at IS NULL)`,
		s.Settings.Get().GitHub.CloseIssues); err != nil {
		return 0, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT t.id::text, t.repo_owner, t.repo_name, t.issue_number, w.name, e.id, e.created_at,
			coalesce(a.output->>'command', ''), coalesce(a.output->>'output', '')
		FROM tickets t JOIN projects p ON p.id = t.project_id
		JOIN workflow_versions v ON v.id = t.workflow_version_id JOIN workflows w ON w.id = v.workflow_id
		JOIN LATERAL (SELECT id, created_at FROM ticket_events WHERE ticket_id = t.id AND kind = 'workflow_finished'
			ORDER BY id DESC LIMIT 1) e ON true
		LEFT JOIN LATERAL (SELECT output FROM phase_attempts WHERE ticket_id = t.id AND status = 'succeeded' AND output ? 'command'
			AND run = (SELECT max(run) FROM phase_attempts WHERE ticket_id = t.id) ORDER BY finished_at DESC LIMIT 1) a ON true
		WHERE t.close_state = 'pending' AND p.followed ORDER BY e.id`)
	if err != nil {
		return 0, err
	}
	var list []finished
	for rows.Next() {
		var f finished
		if err := rows.Scan(&f.id, &f.owner, &f.repo, &f.number, &f.workflow, &f.event, &f.at, &f.command, &f.output); err != nil {
			rows.Close()
			return 0, err
		}
		list = append(list, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	closed := 0
	for _, f := range list {
		state, msg := s.closeOne(ctx, f)
		switch state {
		case "pending": // a read failed; nothing was written, so the next pass tries again
			s.log().Warn("could not read the issue to close", "ticket", f.id, "error", msg)
		case "done":
			// The state daftpunk wrote is recorded, so the next read is not taken as a change (design rule R8).
			if _, err := s.Pool.Exec(ctx, `UPDATE tickets SET close_state = 'done', issue_state = 'closed', issue_state_seen = 'closed',
				updated_at = now() WHERE id::text = $1`, f.id); err != nil {
				return closed, err
			}
			_ = tickets.Record(ctx, s.Pool, f.id, "issue_closed", "", "", tickets.SourceGitHub, map[string]any{"number": f.number})
			closed++
		default:
			if _, err := s.Pool.Exec(ctx, `UPDATE tickets SET close_state = $2, updated_at = now() WHERE id::text = $1`, f.id, state); err != nil {
				return closed, err
			}
			_ = tickets.Record(ctx, s.Pool, f.id, "issue_close_failed", "", "", tickets.SourceGitHub,
				map[string]any{"state": state, "reason": truncate(msg, 500)})
		}
	}
	return closed, nil
}

func (s *Service) closeOne(ctx context.Context, f finished) (state, msg string) {
	mark := fmt.Sprintf("<!-- daftpunk:finished:%s:%d -->", f.id, f.event)
	// An hour of slack covers a computer clock that differs from GitHub's.
	found, err := s.Out.HasIssueComment(ctx, f.owner, f.repo, f.number, mark, f.at.Add(-time.Hour))
	if err != nil {
		return "pending", err.Error()
	}
	outcome := func(err error, doing string) (string, string) {
		if ghcli.Rejected(err) {
			return "rejected", "GitHub refused " + doing + ": " + err.Error()
		}
		return "unknown", doing + " had an unknown outcome, so it was not repeated; check the issue: " + err.Error()
	}
	if !found {
		if err := s.Out.CommentOnIssue(ctx, f.owner, f.repo, f.number, finishedComment(f, mark)); err != nil {
			return outcome(err, "commenting on the issue")
		}
	}
	if err := s.Out.CloseIssue(ctx, f.owner, f.repo, f.number); err != nil {
		return outcome(err, "closing the issue")
	}
	return "done", ""
}

// finishedComment says which workflow finished and what its last command printed. The output goes in
// a code block that it cannot end, so nothing in it is rendered or notifies anyone.
func finishedComment(f finished, mark string) string {
	body := fmt.Sprintf("The workflow **%s** finished in daftpunk.\n\n", f.workflow)
	if out := strings.TrimSpace(f.output); out != "" {
		fence := "```"
		for strings.Contains(out, fence) {
			fence += "`"
		}
		body += fmt.Sprintf("Its last command, `%s`, printed:\n\n%stext\n%s\n%s\n\n", f.command, fence, out, fence)
	}
	return body + mark
}
