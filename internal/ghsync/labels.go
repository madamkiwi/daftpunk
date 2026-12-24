package ghsync

import (
	"context"
	"strings"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// The labels that show a ticket's step. They are fixed text, so nothing private reaches a public
// repository. Only these exact names are ever added or removed.
const (
	labelWaiting       = "daftpunk:waiting"
	labelRunning       = "daftpunk:running"
	labelNeedsApproval = "daftpunk:needs-approval"
	labelQuestion      = "daftpunk:question"
	labelFailed        = "daftpunk:failed"
)

var statusLabels = []string{labelWaiting, labelRunning, labelNeedsApproval, labelQuestion, labelFailed}

var labelDescriptions = map[string]string{
	labelWaiting:       "Set by daftpunk: waiting for a dependency, a queue or a worker",
	labelRunning:       "Set by daftpunk: a step is running",
	labelNeedsApproval: "Set by daftpunk: a step waits for the operator's approval",
	labelQuestion:      "Set by daftpunk: a worker asked a question",
	labelFailed:        "Set by daftpunk: a step failed and waits for the operator",
}

// isStatusLabel reports whether a label has the daftpunk: prefix. Label rules cannot use one.
func isStatusLabel(l string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(l)), "daftpunk:")
}

// canonicalStatusLabel returns the status label a name matches, ignoring case, as GitHub does.
func canonicalStatusLabel(l string) (string, bool) {
	for _, s := range statusLabels {
		if strings.EqualFold(l, s) {
			return s, true
		}
	}
	return "", false
}

// splitStatusLabels separates daftpunk's own status labels from the rest, so the sync never reads
// them back as a change to the ticket (design rule R8).
func splitStatusLabels(in []string) (others, status []string) {
	others, status = []string{}, []string{}
	for _, l := range in {
		if c, ok := canonicalStatusLabel(l); ok {
			status = append(status, c)
		} else {
			others = append(others, l)
		}
	}
	return others, status
}

// SetStatusLabels gives each issue with a workflow the one label for its step, and removes it when
// the workflow finishes or is cancelled, when github.statusLabel is on. The wanted label comes from
// the ticket's state on every pass, so a missed update or a restart corrects itself, and only a
// difference is written. Adding and removing a label are safe to repeat (design rule R9). A refused
// write is recorded once and not retried until the wanted label changes; anything else is retried.
// Nothing here fails or delays the workflow.
func (s *Service) SetStatusLabels(ctx context.Context) error {
	if s.Out == nil || !s.Settings.Get().GitHub.StatusLabel {
		return nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT t.id::text, t.repo_owner, t.repo_name, t.issue_number, t.status_labels_seen,
			t.status_label_failed, t.status_label_refused,
			CASE t.workflow_status
				WHEN 'attached' THEN $1
				WHEN 'in_progress' THEN CASE t.phase_status
					WHEN 'running' THEN $2
					WHEN 'failed' THEN $5
					WHEN 'blocked' THEN CASE
						WHEN EXISTS (SELECT 1 FROM escalations e WHERE e.ticket_id = t.id AND e.attempt_id = t.phase_attempt_id
							AND e.answered_at IS NULL) THEN $4
						WHEN a.approved_at IS NULL AND coalesce(v.phases @> jsonb_build_array(jsonb_build_object('key', t.current_phase,
							'conditions', jsonb_build_array(jsonb_build_object('type', 'human_approval')))), false) THEN $3
						ELSE $2 END
					ELSE $1 END
				ELSE '' END
		FROM tickets t JOIN projects p ON p.id = t.project_id
		LEFT JOIN phase_attempts a ON a.id = t.phase_attempt_id
		LEFT JOIN workflow_versions v ON v.id = t.workflow_version_id
		WHERE p.followed AND t.kind = 'issue' AND t.removed_at IS NULL AND t.issue_number IS NOT NULL`,
		labelWaiting, labelRunning, labelNeedsApproval, labelQuestion, labelFailed)
	if err != nil {
		return err
	}
	type item struct {
		id, owner, repo string
		number          int
		seen            []string
		failed, wanted  string
		refused         bool
	}
	var list []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.owner, &it.repo, &it.number, &it.seen, &it.failed, &it.refused, &it.wanted); err != nil {
			rows.Close()
			return err
		}
		if it.wanted == "" && len(it.seen) == 0 {
			continue
		}
		if len(it.seen) == 1 && it.seen[0] == it.wanted {
			continue
		}
		if it.refused && it.failed == it.wanted {
			continue
		}
		list = append(list, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	ensured := map[string]bool{}
	for _, it := range list {
		refused, werr := s.writeLabel(ctx, ensured, it.owner, it.repo, it.number, it.wanted, it.seen)
		if werr == nil {
			if _, err := s.Pool.Exec(ctx, `UPDATE tickets SET status_labels_seen = $2, status_label_failed = '',
				status_label_refused = false WHERE id::text = $1`, it.id, wantedList(it.wanted)); err != nil {
				return err
			}
			continue
		}
		s.log().Warn("could not set the status label", "ticket", it.id, "error", werr.Error())
		if it.failed == it.wanted {
			continue // already recorded
		}
		if _, err := s.Pool.Exec(ctx, `UPDATE tickets SET status_label_failed = $2, status_label_refused = $3
			WHERE id::text = $1`, it.id, it.wanted, refused); err != nil {
			return err
		}
		_ = tickets.Record(ctx, s.Pool, it.id, "issue_label_failed", "", "", tickets.SourceGitHub,
			map[string]any{"label": it.wanted, "refused": refused, "reason": truncate(werr.Error(), 500)})
	}
	return nil
}

func wantedList(w string) []string {
	if w == "" {
		return []string{}
	}
	return []string{w}
}

// writeLabel adds the wanted label, then removes the other status labels the issue shows.
func (s *Service) writeLabel(ctx context.Context, ensured map[string]bool, owner, repo string, number int, wanted string, seen []string) (refused bool, err error) {
	if wanted != "" {
		key := owner + "/" + repo + "/" + wanted
		if !ensured[key] {
			if err := s.Out.EnsureLabel(ctx, owner, repo, wanted, "5319e7", labelDescriptions[wanted]); err != nil {
				return ghcli.Rejected(err), err
			}
			ensured[key] = true
		}
		if err := s.Out.AddIssueLabel(ctx, owner, repo, number, wanted); err != nil {
			return ghcli.Rejected(err), err
		}
	}
	for _, l := range seen {
		if l == wanted {
			continue
		}
		if err := s.Out.RemoveIssueLabel(ctx, owner, repo, number, l); err != nil {
			return ghcli.Rejected(err), err
		}
	}
	return false, nil
}
