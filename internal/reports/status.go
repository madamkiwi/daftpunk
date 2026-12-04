// Package reports builds project status updates from daftpunk's own data and posts them to the
// GitHub Project. A report covers what changed since the last posted update: done, merged, in
// review, open pull requests, in progress, blocked, feedback awaiting a response, new, and agent
// activity. It suggests a health value: at risk when anything is blocked, off track when nothing
// has moved for a week, otherwise on track. The operator can preview it at any time; posting
// needs reports.postStatusUpdates and an explicit request.
package reports

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/settings"
)

// Poster is what posting needs from GitHub. ghcli.Client implements it; tests use a fake.
type Poster interface {
	RecentStatusUpdates(ctx context.Context, projectID string) ([]ghcli.StatusUpdate, error)
	CreateStatusUpdate(ctx context.Context, projectID, body, status, startDate string) (string, error)
}

type Service struct {
	Pool     *pgxpool.Pool
	Settings *settings.Store
	GitHub   Poster
	Now      func() time.Time
}

var (
	ErrNotFound   = errors.New("not found")
	ErrPostingOff = errors.New("posting status updates is off (reports.postStatusUpdates)")
)

// InputError is a request the caller can fix.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

// Healths are the status values GitHub accepts.
var Healths = []string{"ON_TRACK", "AT_RISK", "OFF_TRACK", "INACTIVE", "COMPLETE"}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

type Item struct {
	TicketID string `json:"ticketId"`
	Ref      string `json:"ref"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	Detail   string `json:"detail"`
}

type Section struct {
	Key   string `json:"key"`
	Title string `json:"title"`
	Items []Item `json:"items"`
}

type Activity struct {
	Runs           int            `json:"runs"`
	ByKind         map[string]int `json:"byKind"`
	CostUSD        float64        `json:"costUsd"`
	PhasesFinished int            `json:"phasesFinished"`
}

// Preview is a report as it would be posted now.
type Preview struct {
	ProjectID string    `json:"projectId"`
	Since     time.Time `json:"since"`
	Until     time.Time `json:"until"`
	Suggested string    `json:"suggested"`
	Reason    string    `json:"reason"`
	Sections  []Section `json:"sections"`
	Activity  Activity  `json:"activity"`
	Body      string    `json:"body"`
}

const ticketItem = `t.id::text,
	CASE WHEN t.issue_number IS NULL THEN 'not filed' ELSE t.repo_owner || '/' || t.repo_name || '#' || t.issue_number END,
	t.title, t.url`

// sections are the report's parts, each a query over the project's tickets ($1 project, $2 since,
// $3 until) returning ticket id, reference, title, address, and a detail.
var sections = []struct{ key, title, sql string }{
	{"done", "Done", `SELECT DISTINCT ON (t.id) ` + ticketItem + `, '' FROM tickets t JOIN ticket_events e ON e.ticket_id = t.id
		WHERE t.project_id::text = $1 AND e.kind = 'closed' AND e.created_at > $2 AND e.created_at <= $3 AND t.state = 'closed'`},
	{"merged", "Merged", `SELECT DISTINCT ON (t.id) ` + ticketItem + `, coalesce(e.detail->>'pullRequest', '') FROM tickets t
		JOIN ticket_events e ON e.ticket_id = t.id
		WHERE t.project_id::text = $1 AND e.kind = 'merged' AND e.created_at > $2 AND e.created_at <= $3`},
	{"in_review", "In review", `SELECT ` + ticketItem + `, t.current_phase FROM tickets t
		WHERE t.project_id::text = $1 AND t.removed_at IS NULL AND t.state = 'awaiting_validation' AND $2::timestamptz <= $3`},
	{"open_prs", "Open pull requests", `SELECT ` + ticketItem + `, t.pr_url FROM tickets t
		WHERE t.project_id::text = $1 AND t.removed_at IS NULL AND t.pr_number IS NOT NULL AND t.state <> 'closed' AND $2::timestamptz <= $3`},
	{"in_progress", "In progress", `SELECT ` + ticketItem + `, t.current_phase FROM tickets t
		WHERE t.project_id::text = $1 AND t.removed_at IS NULL AND t.state IN ('planning', 'executing') AND $2::timestamptz <= $3`},
	{"blocked", "Blocked", `SELECT ` + ticketItem + `,
			CASE WHEN t.phase_status = 'failed' THEN 'a step failed: ' || t.blocked_reason
				WHEN t.state = 'awaiting_input' THEN 'waiting for your answer'
				ELSE 'blocked by an open issue' END
		FROM tickets t WHERE t.project_id::text = $1 AND t.removed_at IS NULL AND t.state <> 'closed' AND (
			t.phase_status = 'failed' OR t.state = 'awaiting_input' OR EXISTS (
				SELECT 1 FROM ticket_dependencies d LEFT JOIN tickets b ON b.id = d.blocker_ticket_id
				WHERE d.ticket_id = t.id AND coalesce(b.state, d.blocker_state) <> 'closed'))
			AND $2::timestamptz <= $3`},
	{"feedback", "Feedback awaiting a response", `SELECT f.id::text, f.repo_owner || '/' || f.repo_name || '#' || f.pr_number, f.pr_title,
			f.pr_url, f.author || ' ' || lower(replace(f.state, '_', ' '))
		FROM pr_feedback f JOIN project_repos r ON r.repo_owner = f.repo_owner AND r.repo_name = f.repo_name
		WHERE r.project_id::text = $1 AND f.status = 'new' AND $2::timestamptz <= $3`},
	{"new", "New", `SELECT ` + ticketItem + `, t.kind FROM tickets t
		WHERE t.project_id::text = $1 AND t.removed_at IS NULL AND t.created_at > $2 AND t.created_at <= $3`},
}

// window is since the last posted update's end, or the last week when none was posted.
func (s *Service) window(ctx context.Context, projectID string) (time.Time, time.Time, error) {
	until := s.now()
	var since *time.Time
	err := s.Pool.QueryRow(ctx, `SELECT max(until) FROM project_reports WHERE project_id::text = $1 AND state = 'posted'`, projectID).Scan(&since)
	if err != nil {
		return until, until, err
	}
	if since == nil {
		return until.Add(-7 * 24 * time.Hour), until, nil
	}
	return *since, until, nil
}

// Build makes the report as it would be posted now.
func (s *Service) Build(ctx context.Context, projectID string) (Preview, error) {
	var title string
	err := s.Pool.QueryRow(ctx, `SELECT title FROM projects WHERE id::text = $1`, projectID).Scan(&title)
	if errors.Is(err, pgx.ErrNoRows) {
		return Preview{}, ErrNotFound
	}
	if err != nil {
		return Preview{}, err
	}
	since, until, err := s.window(ctx, projectID)
	if err != nil {
		return Preview{}, err
	}
	p := Preview{ProjectID: projectID, Since: since, Until: until, Sections: []Section{}}
	for _, sec := range sections {
		rows, err := s.Pool.Query(ctx, sec.sql+` LIMIT 200`, projectID, since, until)
		if err != nil {
			return p, fmt.Errorf("%s: %w", sec.key, err)
		}
		out := Section{Key: sec.key, Title: sec.title, Items: []Item{}}
		for rows.Next() {
			var it Item
			if err := rows.Scan(&it.TicketID, &it.Ref, &it.Title, &it.URL, &it.Detail); err != nil {
				rows.Close()
				return p, err
			}
			out.Items = append(out.Items, it)
		}
		rows.Close()
		p.Sections = append(p.Sections, out)
	}

	// Agent activity: dispatched runs on this project's tickets and planner runs in its conversation.
	p.Activity.ByKind = map[string]int{}
	rows, err := s.Pool.Query(ctx, `SELECT r.kind, count(*), coalesce(sum(r.cost_usd), 0) FROM runs r WHERE r.created_at > $2 AND r.created_at <= $3 AND (
			r.id IN (SELECT a.run_id FROM phase_attempts a JOIN tickets t ON t.id = a.ticket_id WHERE t.project_id::text = $1)
			OR (r.kind = 'planner' AND r.turn IN (SELECT m.turn FROM planner_messages m JOIN planner_conversations c ON c.id = m.conversation_id
				WHERE c.project_id::text = $1)))
		GROUP BY r.kind`, projectID, since, until)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var kind string
		var n int
		var cost float64
		if err := rows.Scan(&kind, &n, &cost); err != nil {
			rows.Close()
			return p, err
		}
		p.Activity.ByKind[kind] = n
		p.Activity.Runs += n
		p.Activity.CostUSD += cost
	}
	rows.Close()
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM phase_attempts a JOIN tickets t ON t.id = a.ticket_id
		WHERE t.project_id::text = $1 AND a.status = 'succeeded' AND a.finished_at > $2 AND a.finished_at <= $3`, projectID, since, until).
		Scan(&p.Activity.PhasesFinished); err != nil {
		return p, err
	}

	p.Suggested, p.Reason, err = s.suggest(ctx, projectID, p)
	if err != nil {
		return p, err
	}
	p.Body = render(title, p, "")
	return p, nil
}

// suggest proposes a health value: at risk when anything is blocked, off track when nothing has
// moved for a week, otherwise on track.
func (s *Service) suggest(ctx context.Context, projectID string, p Preview) (string, string, error) {
	for _, sec := range p.Sections {
		if sec.Key == "blocked" && len(sec.Items) > 0 {
			return "AT_RISK", fmt.Sprintf("%d %s blocked", len(sec.Items), plural(len(sec.Items), "ticket is", "tickets are")), nil
		}
	}
	var moved int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM ticket_events e JOIN tickets t ON t.id = e.ticket_id
		WHERE t.project_id::text = $1 AND e.created_at > $2`, projectID, s.now().Add(-7*24*time.Hour)).Scan(&moved); err != nil {
		return "", "", err
	}
	if moved == 0 {
		return "OFF_TRACK", "nothing has moved for a week", nil
	}
	return "ON_TRACK", "work is moving and nothing is blocked", nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func marker(id string) string { return "<!-- daftpunk:report:" + id + " -->" }

// render writes the report in Markdown. A note from the operator, when given, comes first.
func render(title string, p Preview, note string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "**%s: status since %s**\n\n", title, p.Since.Format("2 January 2006"))
	if note = strings.TrimSpace(note); note != "" {
		sb.WriteString(note + "\n\n")
	}
	for _, sec := range p.Sections {
		fmt.Fprintf(&sb, "### %s (%d)\n\n", sec.Title, len(sec.Items))
		if len(sec.Items) == 0 {
			sb.WriteString("None.\n\n")
			continue
		}
		for i, it := range sec.Items {
			if i == 15 {
				fmt.Fprintf(&sb, "- and %d more\n", len(sec.Items)-15)
				break
			}
			ref := it.Ref
			if it.URL != "" && sec.Key != "merged" && sec.Key != "open_prs" {
				ref = "[" + it.Ref + "](" + it.URL + ")"
			}
			line := "- " + ref + " " + it.Title
			if it.Detail != "" {
				if strings.HasPrefix(it.Detail, "https://") {
					line += " ([pull request](" + it.Detail + "))"
				} else {
					line += " (" + it.Detail + ")"
				}
			}
			sb.WriteString(line + "\n")
		}
		sb.WriteString("\n")
	}
	a := p.Activity
	sb.WriteString("### Agent activity\n\n")
	if a.Runs == 0 {
		sb.WriteString("No agent runs.\n")
	} else {
		parts := []string{}
		for _, k := range []string{"dispatch", "planner"} {
			if a.ByKind[k] > 0 {
				parts = append(parts, fmt.Sprintf("%d %s", a.ByKind[k], k))
			}
		}
		fmt.Fprintf(&sb, "%d %s (%s), $%.2f; %d %s finished.\n", a.Runs, plural(a.Runs, "run", "runs"), strings.Join(parts, ", "),
			a.CostUSD, a.PhasesFinished, plural(a.PhasesFinished, "workflow step", "workflow steps"))
	}
	return sb.String()
}

// Report is a status update daftpunk posted or tried to post.
type Report struct {
	ID        string     `json:"id"`
	Since     time.Time  `json:"since"`
	Until     time.Time  `json:"until"`
	Health    string     `json:"health"`
	Suggested string     `json:"suggested"`
	Body      string     `json:"body"`
	State     string     `json:"state"`
	Error     string     `json:"error"`
	CreatedAt time.Time  `json:"createdAt"`
	PostedAt  *time.Time `json:"postedAt"`
}

func (s *Service) List(ctx context.Context, projectID string) ([]Report, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text, since, until, health, suggested, body, state, error, created_at, posted_at
		FROM project_reports WHERE project_id::text = $1 ORDER BY created_at DESC LIMIT 50`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Report{}
	for rows.Next() {
		var r Report
		if err := rows.Scan(&r.ID, &r.Since, &r.Until, &r.Health, &r.Suggested, &r.Body, &r.State, &r.Error, &r.CreatedAt, &r.PostedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Post builds the report now and posts it with the chosen health and an optional note. It needs
// reports.postStatusUpdates. The body carries a hidden marker, so a retry finds an update that was
// already posted instead of posting it twice (design rule R9).
func (s *Service) Post(ctx context.Context, projectID, health, note string) (Report, error) {
	if !s.Settings.Get().Reports.PostStatusUpdates {
		return Report{}, ErrPostingOff
	}
	p, err := s.Build(ctx, projectID)
	if err != nil {
		return Report{}, err
	}
	if health == "" {
		health = p.Suggested
	}
	if !valid(health) {
		return Report{}, &InputError{Msg: "health must be one of " + strings.Join(Healths, ", ")}
	}
	var title, node string
	if err := s.Pool.QueryRow(ctx, `SELECT title, github_id FROM projects WHERE id::text = $1`, projectID).Scan(&title, &node); err != nil {
		return Report{}, err
	}
	id := uuid.NewString()
	body := render(title, p, note) + "\n" + marker(id)
	state, githubID, msg := s.send(ctx, node, id, body, health, p.Since)
	var postedAt any
	if state == "posted" {
		postedAt = s.now()
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO project_reports (id, project_id, since, until, health, suggested, body, state, github_id, error, posted_at)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, projectID, p.Since, p.Until, health, p.Suggested, body, state, githubID, msg, postedAt); err != nil {
		return Report{}, err
	}
	return s.get(ctx, id)
}

// Retry tries again to post a report whose outcome was unknown or that GitHub refused. It looks
// for the report's marker among the project's recent updates first.
func (s *Service) Retry(ctx context.Context, reportID string) (Report, error) {
	if !s.Settings.Get().Reports.PostStatusUpdates {
		return Report{}, ErrPostingOff
	}
	var node, body, health, state string
	var since time.Time
	err := s.Pool.QueryRow(ctx, `SELECT p.github_id, r.body, r.health, r.state, r.since FROM project_reports r
		JOIN projects p ON p.id = r.project_id WHERE r.id::text = $1`, reportID).Scan(&node, &body, &health, &state, &since)
	if errors.Is(err, pgx.ErrNoRows) {
		return Report{}, ErrNotFound
	}
	if err != nil {
		return Report{}, err
	}
	if state == "posted" {
		return Report{}, &InputError{Msg: "the report is already posted"}
	}
	newState, githubID, msg := s.send(ctx, node, reportID, body, health, since)
	if _, err := s.Pool.Exec(ctx, `UPDATE project_reports SET state = $2, github_id = $3, error = $4,
		posted_at = CASE WHEN $2 = 'posted' THEN now() ELSE posted_at END WHERE id::text = $1`, reportID, newState, githubID, msg); err != nil {
		return Report{}, err
	}
	return s.get(ctx, reportID)
}

func (s *Service) send(ctx context.Context, node, id, body, health string, since time.Time) (state, githubID, msg string) {
	recent, err := s.GitHub.RecentStatusUpdates(ctx, node)
	if err != nil {
		return "unknown", "", "could not check the project's recent updates before posting, so nothing was posted: " + err.Error()
	}
	for _, u := range recent {
		if strings.Contains(u.Body, marker(id)) {
			return "posted", u.ID, ""
		}
	}
	githubID, err = s.GitHub.CreateStatusUpdate(ctx, node, body, health, since.Format("2006-01-02"))
	switch {
	case err == nil:
		return "posted", githubID, ""
	case ghcli.Rejected(err):
		return "rejected", "", "GitHub refused the status update: " + err.Error()
	}
	return "unknown", "", "posting had an unknown outcome, so it was not repeated; retry to check and post: " + err.Error()
}

func (s *Service) get(ctx context.Context, id string) (Report, error) {
	var r Report
	err := s.Pool.QueryRow(ctx, `SELECT id::text, since, until, health, suggested, body, state, error, created_at, posted_at
		FROM project_reports WHERE id::text = $1`, id).
		Scan(&r.ID, &r.Since, &r.Until, &r.Health, &r.Suggested, &r.Body, &r.State, &r.Error, &r.CreatedAt, &r.PostedAt)
	return r, err
}

func valid(h string) bool {
	for _, v := range Healths {
		if v == h {
			return true
		}
	}
	return false
}
