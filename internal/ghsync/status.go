package ghsync

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// maxStatusText is how much posted text is kept.
const maxStatusText = 1000

// statusComment is a queued comment with what is needed to decide whether it is still wanted.
type statusComment struct {
	id, event                int64
	ticket, owner, repo      string
	number                   int
	kind, workflow           string
	detail                   map[string]any
	created                  time.Time
	issueOpen, wanted, noted bool
}

// PostStatus posts the comments the engine queued when a workflow started, waited for approval,
// asked a question, or failed, when github.commentStatus is on. A comment whose wait ended before
// it was posted is dropped, and so is one for a closed issue. Each carries a marker that is looked
// for first, a request GitHub refuses is recorded once and not retried, and an unknown outcome is
// not repeated (design rule R9). Nothing here fails or delays the workflow.
func (s *Service) PostStatus(ctx context.Context) error {
	if s.Out == nil {
		return nil
	}
	cfg := s.Settings.Get().GitHub
	if !cfg.CommentStatus {
		// Turning the switch on later never comments on earlier events.
		_, err := s.Pool.Exec(ctx, `UPDATE issue_comments SET state = 'skipped', error = 'github.commentStatus is off'
			WHERE state = 'pending'`)
		return err
	}
	rows, err := s.Pool.Query(ctx, `SELECT c.id, c.event_id, c.ticket_id::text, t.repo_owner, t.repo_name, t.issue_number,
			c.kind, c.detail, c.created_at, c.noted, coalesce(w.name, ''),
			t.issue_state = 'open' AND t.removed_at IS NULL AND p.followed,
			CASE c.kind
				WHEN 'started' THEN true
				WHEN 'approval' THEN a.status = 'blocked' AND t.phase_attempt_id = c.attempt_id
				WHEN 'question' THEN a.status = 'blocked' AND t.phase_attempt_id = c.attempt_id AND e.answered_at IS NULL
				WHEN 'failed' THEN a.status = 'failed' AND t.phase_attempt_id = c.attempt_id AND t.phase_status = 'failed'
			END
		FROM issue_comments c JOIN tickets t ON t.id = c.ticket_id JOIN projects p ON p.id = t.project_id
		LEFT JOIN workflow_versions v ON v.id = t.workflow_version_id LEFT JOIN workflows w ON w.id = v.workflow_id
		LEFT JOIN phase_attempts a ON a.id = c.attempt_id LEFT JOIN escalations e ON e.id = c.escalation_id
		WHERE c.state = 'pending' ORDER BY c.id`)
	if err != nil {
		return err
	}
	var list []statusComment
	for rows.Next() {
		var c statusComment
		var raw []byte
		var wanted *bool
		if err := rows.Scan(&c.id, &c.event, &c.ticket, &c.owner, &c.repo, &c.number, &c.kind, &raw, &c.created, &c.noted,
			&c.workflow, &c.issueOpen, &wanted); err != nil {
			rows.Close()
			return err
		}
		c.wanted = wanted != nil && *wanted
		_ = json.Unmarshal(raw, &c.detail)
		list = append(list, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	private := map[string]bool{}
	for _, c := range list {
		if !c.issueOpen || !c.wanted {
			if _, err := s.Pool.Exec(ctx, `UPDATE issue_comments SET state = 'skipped', error = 'no longer needed'
				WHERE id = $1 AND state = 'pending'`, c.id); err != nil {
				return err
			}
			continue
		}
		state, msg := s.postOne(ctx, c, cfg.Mention, private)
		switch state {
		case "pending": // a read failed; nothing was written, so the next pass tries again
			s.log().Warn("could not read the issue to comment on", "ticket", c.ticket, "error", msg)
			if !c.noted {
				if _, err := s.Pool.Exec(ctx, `UPDATE issue_comments SET noted = true, error = $2 WHERE id = $1`, c.id, truncate(msg, 500)); err != nil {
					return err
				}
				_ = tickets.Record(ctx, s.Pool, c.ticket, "issue_comment_failed", "", "", tickets.SourceGitHub,
					map[string]any{"state": "pending", "kind": c.kind, "reason": truncate(msg, 500)})
			}
		case "done":
			if _, err := s.Pool.Exec(ctx, `UPDATE issue_comments SET state = 'done', error = '', posted_at = now() WHERE id = $1`, c.id); err != nil {
				return err
			}
		default:
			if _, err := s.Pool.Exec(ctx, `UPDATE issue_comments SET state = $2, error = $3, noted = true WHERE id = $1`,
				c.id, state, truncate(msg, 500)); err != nil {
				return err
			}
			_ = tickets.Record(ctx, s.Pool, c.ticket, "issue_comment_failed", "", "", tickets.SourceGitHub,
				map[string]any{"state": state, "kind": c.kind, "reason": truncate(msg, 500)})
		}
	}
	return nil
}

func (s *Service) postOne(ctx context.Context, c statusComment, mention string, private map[string]bool) (state, msg string) {
	mark := fmt.Sprintf("<!-- daftpunk:status:%s:%d -->", c.ticket, c.event)
	// An hour of slack covers a computer clock that differs from GitHub's.
	found, err := s.Out.HasIssueComment(ctx, c.owner, c.repo, c.number, mark, c.created.Add(-time.Hour))
	if err != nil {
		return "pending", err.Error()
	}
	if found {
		return "done", ""
	}
	// Questions and approval prompts are shown only when the repository is known to be private.
	showText := false
	if c.kind == "question" || c.kind == "approval" {
		key := c.owner + "/" + c.repo
		p, ok := private[key]
		if !ok {
			p, err = s.Out.RepoPrivate(ctx, c.owner, c.repo)
			if err != nil {
				p = false // cannot be confirmed, so treat it as public
			}
			private[key] = p
		}
		showText = p
	}
	if err := s.Out.CommentOnIssue(ctx, c.owner, c.repo, c.number, statusBody(c, mention, showText, mark)); err != nil {
		if ghcli.Rejected(err) {
			return "rejected", "GitHub refused the comment: " + err.Error()
		}
		return "unknown", "commenting on the issue had an unknown outcome, so it was not repeated; check the issue: " + err.Error()
	}
	return "done", ""
}

func str(m map[string]any, k string) string {
	v, _ := m[k].(string)
	return v
}

// statusBody builds a comment. Everything that did not come from daftpunk goes in a code block
// that it cannot end, so nothing in it is rendered or notifies anyone. The operator's mention, which
// comes only from the setting, is outside the block.
func statusBody(c statusComment, mention string, showText bool, mark string) string {
	var b strings.Builder
	if c.kind != "started" && mention != "" {
		b.WriteString("@" + mention + " ")
	}
	switch c.kind {
	case "started":
		b.WriteString("A workflow started in daftpunk:\n\n" + block(c.workflow))
	case "approval":
		if showText {
			b.WriteString("A step is waiting for your approval in daftpunk. Replies here are not read; act in daftpunk.\n\n" +
				block(str(c.detail, "step")+"\n"+str(c.detail, "prompt")+whyLine(c.detail)))
		} else {
			b.WriteString("An approval is waiting for you in daftpunk. Replies here are not read; act in daftpunk.\n")
			if w := str(c.detail, "why"); w != "" {
				b.WriteString(w + ".\n")
			}
		}
	case "question":
		if showText {
			b.WriteString("A worker asked a question in daftpunk. Replies here are not read; answer in daftpunk.\n\n" +
				block(str(c.detail, "step")+"\n"+str(c.detail, "question")))
		} else {
			b.WriteString("A question is waiting for you in daftpunk. Replies here are not read; answer in daftpunk.\n")
		}
	case "failed":
		text := "Step: " + str(c.detail, "step")
		if cmd := str(c.detail, "command"); cmd != "" {
			text += "\nCommand: " + cmd
		}
		text += "\nFailure: " + failureText(str(c.detail, "failure"), c.detail["code"])
		if n, _ := c.detail["tries"].(float64); n > 1 {
			text += fmt.Sprintf(" (after %d tries)", int(n))
		}
		b.WriteString("A step failed in daftpunk and is waiting for you. Replies here are not read; see the error and retry in daftpunk.\n\n" + block(text))
	}
	b.WriteString("\n" + mark)
	return b.String()
}

func failureText(kind string, code any) string {
	switch kind {
	case "exit":
		n, _ := code.(float64)
		return fmt.Sprintf("the command exited with code %d", int(n))
	case "timeout":
		return "the command ran past its time limit"
	case "server_stopped":
		return "the daftpunk server stopped"
	case "lease_lost":
		return "the ticket's lease was lost"
	}
	return "the step failed"
}

// block cuts text to maxStatusText characters and puts it in a code block it cannot end.
func block(text string) string {
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > maxStatusText {
		text = string(r[:maxStatusText]) + "…"
	}
	fence := "```"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	return fence + "text\n" + text + "\n" + fence + "\n"
}

// whyLine is the line saying why an approval came back. It holds only step names and an exit code,
// never a command's output.
func whyLine(d map[string]any) string {
	if w := str(d, "why"); w != "" {
		return "\n" + w
	}
	return ""
}
