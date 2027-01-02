package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// labelRule mirrors ghsync.LabelRule, read straight from the project row.
type labelRule struct {
	Label      string `json:"label"`
	WorkflowID string `json:"workflowId"`
}

// applyLabelRules lets a project's label rules pick up issues without the operator: an issue that
// carries a rule's label gets that rule's workflow attached and started. It runs on every
// reconcile, before ready phases are dispatched, and returns how many tickets it started.
//
// A rule acts only when all of these hold, so it never takes over work a person is handling:
//   - the project is followed, not closed, and has dispatch on (the operator's one switch);
//   - the ticket is an open, unarchived issue still on the project, in the draft state (a to-do
//     or backlog Status, or none);
//   - the ticket never had a workflow. A finished, cancelled, or operator-attached workflow is the
//     operator's to repeat. The engine checks this again under the ticket lock.
//
// Starting goes through the engine's Start, so the shared dependency check (design rule R3)
// applies. A ticket whose start is refused stays attached and is tried again on later passes.
func (d *Dispatcher) applyLabelRules(ctx context.Context) (int, error) {
	rows, err := d.Pool.Query(ctx, `SELECT t.id::text, t.labels, p.label_rules
		FROM tickets t JOIN projects p ON p.id = t.project_id
		WHERE p.followed AND p.dispatch_enabled AND NOT p.closed AND p.label_rules <> '[]'::jsonb
			AND t.kind = 'issue' AND t.issue_state = 'open' AND t.removed_at IS NULL AND NOT t.archived
			AND t.state = 'draft' AND t.workflow_version_id IS NULL AND cardinality(t.labels) > 0
		ORDER BY t.issue_number, t.repo_owner, t.repo_name, t.created_at`)
	if err != nil {
		return 0, err
	}
	type match struct{ ticket, label, workflow string }
	var matches []match
	for rows.Next() {
		var id string
		var labels []string
		var raw []byte
		if err := rows.Scan(&id, &labels, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		var rules []labelRule
		if json.Unmarshal(raw, &rules) != nil {
			continue
		}
		if r, ok := firstRule(rules, labels); ok {
			matches = append(matches, match{id, r.Label, r.WorkflowID})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, m := range matches {
		if err := d.Engine.AttachByLabel(ctx, m.ticket, m.workflow, m.label); err != nil {
			d.warnOnce(m.ticket, "dispatch: label rule could not attach", err)
		}
	}

	// Start every rule-attached ticket still waiting, including ones a dependency or a queue held back
	// before. The lowest issue number goes first: created_at is when a sync first saw the issue, and one
	// sync can store a newer issue before an older one.
	rows, err = d.Pool.Query(ctx, `SELECT t.id::text FROM tickets t JOIN projects p ON p.id = t.project_id
		WHERE t.attached_by_label <> '' AND t.workflow_status = 'attached' AND t.state <> 'closed'
			AND t.removed_at IS NULL AND p.followed AND p.dispatch_enabled AND NOT p.closed
		ORDER BY t.priority, t.issue_number, t.created_at`)
	if err != nil {
		return 0, err
	}
	var waiting []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		waiting = append(waiting, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	started := 0
	for _, id := range waiting {
		if err := d.Engine.Start(ctx, id, tickets.SourceDispatcher); err != nil {
			d.warnOnce(id, "dispatch: label rule could not start", err)
			continue
		}
		started++
	}
	return started, nil
}

// firstRule returns the first rule, in list order, whose label the issue carries.
func firstRule(rules []labelRule, labels []string) (labelRule, bool) {
	for _, r := range rules {
		for _, l := range labels {
			if strings.EqualFold(strings.TrimSpace(l), strings.TrimSpace(r.Label)) {
				return r, true
			}
		}
	}
	return labelRule{}, false
}

// warnOnce logs a refusal or error for a ticket once per distinct message, so a rule that keeps
// failing on the same ticket (an open dependency, an archived workflow) does not log every minute.
// Refusals are expected and logged at info; anything else is a warning.
func (d *Dispatcher) warnOnce(ticket, msg string, err error) {
	d.mu.Lock()
	if d.ruleNotes == nil {
		d.ruleNotes = map[string]string{}
	}
	same := d.ruleNotes[ticket] == err.Error()
	d.ruleNotes[ticket] = err.Error()
	d.mu.Unlock()
	if same {
		return
	}
	if errors.Is(err, tickets.ErrRefused) {
		d.log().Info(msg, "ticket", ticket, "reason", err)
		return
	}
	d.log().Warn(msg, "ticket", ticket, "error", err)
}
