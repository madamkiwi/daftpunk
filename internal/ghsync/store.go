package ghsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// StatusOption is one Status field option with the ticket state it maps to.
type StatusOption struct {
	Name string `json:"name"`
	// State is the effective state: the operator's correction, or the name-based mapping.
	State string `json:"state"`
	// Corrected is true when the operator set the state for this option.
	Corrected bool `json:"corrected"`
	// Recognised is false when the name matched nothing and fell back to draft.
	Recognised bool `json:"recognised"`
}

type Repo struct {
	Owner      string `json:"owner"`
	Name       string `json:"name"`
	IssueCount int    `json:"issueCount"`
	Primary    bool   `json:"primary"`
}

// LabelRule attaches and starts a workflow on an issue that carries the label. Rules act only while
// the project's dispatch is on, and only on an open issue in the draft state that never had a
// workflow. The first matching rule, in list order, wins. Labels match without regard to case.
type LabelRule struct {
	Label      string `json:"label"`
	WorkflowID string `json:"workflowId"`
}

type Project struct {
	ID              string            `json:"id"`
	Owner           string            `json:"owner"`
	Number          int               `json:"number"`
	Title           string            `json:"title"`
	URL             string            `json:"url"`
	Closed          bool              `json:"closed"`
	Followed        bool              `json:"followed"`
	DispatchEnabled bool              `json:"dispatchEnabled"`
	LabelRules      []LabelRule       `json:"labelRules"`
	StatusOptions   []StatusOption    `json:"statusOptions"`
	StateMap        map[string]string `json:"stateMap"`
	Repos           []Repo            `json:"repos"`
	// Counts are open tickets by state, plus "drafts" for draft items and "removed".
	Counts       map[string]int `json:"counts"`
	LastSyncedAt *time.Time     `json:"lastSyncedAt"`
	SyncError    string         `json:"syncError"`
}

const projectCols = `p.id::text, p.owner, p.number, p.title, p.url, p.closed, p.followed, p.dispatch_enabled,
	p.status_options, p.state_map, p.last_synced_at, p.sync_error, p.label_rules`

func scanProject(row pgx.Row) (Project, error) {
	var p Project
	var opts, smap, rules []byte
	err := row.Scan(&p.ID, &p.Owner, &p.Number, &p.Title, &p.URL, &p.Closed, &p.Followed, &p.DispatchEnabled,
		&opts, &smap, &p.LastSyncedAt, &p.SyncError, &rules)
	if err != nil {
		return p, err
	}
	p.LabelRules = []LabelRule{}
	_ = json.Unmarshal(rules, &p.LabelRules)
	var raw []struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(opts, &raw)
	p.StateMap = map[string]string{}
	_ = json.Unmarshal(smap, &p.StateMap)
	p.StatusOptions = []StatusOption{}
	for _, o := range raw {
		state, recognised := MapStatus(o.Name, nil)
		_, corrected := p.StateMap[o.Name]
		if corrected {
			state = p.StateMap[o.Name]
		}
		p.StatusOptions = append(p.StatusOptions, StatusOption{Name: o.Name, State: state, Corrected: corrected,
			Recognised: recognised})
	}
	return p, nil
}

func (s *Service) fillProject(ctx context.Context, p *Project) error {
	p.Repos, p.Counts = []Repo{}, map[string]int{}
	rows, err := s.Pool.Query(ctx, `SELECT repo_owner, repo_name, issue_count, is_primary FROM project_repos
		WHERE project_id = $1 ORDER BY is_primary DESC, issue_count DESC, repo_owner, repo_name`, p.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var r Repo
		if err := rows.Scan(&r.Owner, &r.Name, &r.IssueCount, &r.Primary); err != nil {
			rows.Close()
			return err
		}
		p.Repos = append(p.Repos, r)
	}
	rows.Close()
	rows, err = s.Pool.Query(ctx, `SELECT CASE WHEN removed_at IS NOT NULL THEN 'removed'
			WHEN kind = 'draft' THEN 'drafts' ELSE state END, count(*)
		FROM tickets WHERE project_id = $1 GROUP BY 1`, p.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return err
		}
		p.Counts[k] = n
	}
	return rows.Err()
}

// ListProjects returns followed projects, or every project ever followed when all is true.
func (s *Service) ListProjects(ctx context.Context, all bool) ([]Project, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+projectCols+` FROM projects p WHERE $1 OR p.followed
		ORDER BY p.followed DESC, lower(p.owner), p.number`, all)
	if err != nil {
		return nil, err
	}
	out := []Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.fillProject(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) GetProject(ctx context.Context, id string) (Project, error) {
	p, err := scanProject(s.Pool.QueryRow(ctx, `SELECT `+projectCols+` FROM projects p WHERE p.id::text = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	return p, s.fillProject(ctx, &p)
}

// ProjectPatch changes only the fields it sets (design rule R2).
type ProjectPatch struct {
	// StateMap replaces the operator's mapping corrections. An option left out of the map goes
	// back to the name-based mapping; an empty map clears every correction.
	StateMap *map[string]string
	// PrimaryRepo, as "owner/name", chooses the primary repository. An empty string goes back to
	// the automatic choice.
	PrimaryRepo *string
	// DispatchEnabled lets the dispatcher run workers on this project's tickets.
	DispatchEnabled *bool
	// LabelRules replaces the project's label rules; an empty list removes them all.
	LabelRules *[]LabelRule
}

// UpdateProject applies a patch. A changed mapping re-derives the state of every ticket whose
// state still matches what the old mapping gave it, so a ticket daftpunk has moved on keeps its
// state.
func (s *Service) UpdateProject(ctx context.Context, id string, patch ProjectPatch) (Project, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Project{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var oldRaw []byte
	err = tx.QueryRow(ctx, `SELECT state_map FROM projects WHERE id::text = $1 FOR UPDATE`, id).Scan(&oldRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrNotFound
	}
	if err != nil {
		return Project{}, err
	}

	if patch.StateMap != nil {
		next := map[string]string{}
		for opt, st := range *patch.StateMap {
			if !ValidState(st) {
				return Project{}, &InputError{Msg: fmt.Sprintf("stateMap: %q is not a ticket state (one of %s)", st,
					strings.Join(States, ", "))}
			}
			next[opt] = st
		}
		old := map[string]string{}
		_ = json.Unmarshal(oldRaw, &old)
		b, _ := json.Marshal(next)
		if _, err := tx.Exec(ctx, `UPDATE projects SET state_map = $2, updated_at = now() WHERE id::text = $1`, id, b); err != nil {
			return Project{}, err
		}
		rows, err := tx.Query(ctx, `SELECT id::text, issue_state, status_option, state FROM tickets
			WHERE project_id::text = $1 AND removed_at IS NULL`, id)
		if err != nil {
			return Project{}, err
		}
		type change struct{ id, state string }
		var changes []change
		for rows.Next() {
			var tid, issueState, option, state string
			if err := rows.Scan(&tid, &issueState, &option, &state); err != nil {
				rows.Close()
				return Project{}, err
			}
			if state == TicketState(issueState, option, old) {
				if ns := TicketState(issueState, option, next); ns != state {
					changes = append(changes, change{tid, ns})
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return Project{}, err
		}
		for _, c := range changes {
			if _, err := tickets.Transition(ctx, tx, c.id, c.state, tickets.SourceOperator,
				map[string]any{"reason": "state mapping corrected"}); err != nil {
				return Project{}, err
			}
		}
	}

	if patch.DispatchEnabled != nil {
		if _, err := tx.Exec(ctx, `UPDATE projects SET dispatch_enabled = $2, updated_at = now() WHERE id::text = $1`, id,
			*patch.DispatchEnabled); err != nil {
			return Project{}, err
		}
	}

	if patch.LabelRules != nil {
		rules, err := checkLabelRules(ctx, tx, *patch.LabelRules)
		if err != nil {
			return Project{}, err
		}
		b, _ := json.Marshal(rules)
		if _, err := tx.Exec(ctx, `UPDATE projects SET label_rules = $2, updated_at = now() WHERE id::text = $1`, id, b); err != nil {
			return Project{}, err
		}
	}

	if patch.PrimaryRepo != nil {
		if *patch.PrimaryRepo == "" {
			if _, err := tx.Exec(ctx, `UPDATE project_repos SET primary_chosen = false WHERE project_id::text = $1`, id); err != nil {
				return Project{}, err
			}
			if err := refreshRepos(ctx, tx, id); err != nil {
				return Project{}, err
			}
		} else {
			owner, name, ok := strings.Cut(*patch.PrimaryRepo, "/")
			if !ok || owner == "" || name == "" {
				return Project{}, &InputError{Msg: "primaryRepo must be owner/name"}
			}
			tag, err := tx.Exec(ctx, `UPDATE project_repos SET is_primary = (lower(repo_owner) = lower($2) AND lower(repo_name) = lower($3)),
				primary_chosen = (lower(repo_owner) = lower($2) AND lower(repo_name) = lower($3))
				WHERE project_id::text = $1`, id, owner, name)
			if err != nil {
				return Project{}, err
			}
			var n int
			_ = tx.QueryRow(ctx, `SELECT count(*) FROM project_repos WHERE project_id::text = $1 AND is_primary`, id).Scan(&n)
			if tag.RowsAffected() == 0 || n == 0 {
				return Project{}, &InputError{Msg: fmt.Sprintf("%s has no issues on this project", *patch.PrimaryRepo)}
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return Project{}, err
	}
	return s.GetProject(ctx, id)
}

// checkLabelRules trims each label and refuses an empty or repeated label, and a workflow that does
// not exist or is archived, so a rule saved here can always attach.
func checkLabelRules(ctx context.Context, tx pgx.Tx, in []LabelRule) ([]LabelRule, error) {
	out := make([]LabelRule, 0, len(in))
	seen := map[string]bool{}
	for i, r := range in {
		r.Label = strings.TrimSpace(r.Label)
		if r.Label == "" {
			return nil, &InputError{Msg: fmt.Sprintf("labelRules[%d]: the label is empty", i)}
		}
		if isStatusLabel(r.Label) {
			return nil, &InputError{Msg: fmt.Sprintf("labelRules[%d]: the label %q is one daftpunk sets itself; use another", i, r.Label)}
		}
		if seen[strings.ToLower(r.Label)] {
			return nil, &InputError{Msg: fmt.Sprintf("labelRules: the label %q appears twice", r.Label)}
		}
		seen[strings.ToLower(r.Label)] = true
		var name string
		var archived bool
		err := tx.QueryRow(ctx, `SELECT name, archived FROM workflows WHERE id::text = $1`, r.WorkflowID).Scan(&name, &archived)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, &InputError{Msg: fmt.Sprintf("labelRules[%d]: no workflow has the id %q", i, r.WorkflowID)}
		}
		if err != nil {
			return nil, err
		}
		if archived {
			return nil, &InputError{Msg: fmt.Sprintf("labelRules[%d]: the workflow %q is archived", i, name)}
		}
		out = append(out, r)
	}
	return out, nil
}

type Dependency struct {
	Owner    string  `json:"owner"`
	Repo     string  `json:"repo"`
	Number   int     `json:"number"`
	State    string  `json:"state"`
	Title    string  `json:"title"`
	URL      string  `json:"url"`
	TicketID *string `json:"ticketId"`
}

type Ticket struct {
	ID              string            `json:"id"`
	ProjectID       string            `json:"projectId"`
	ProjectTitle    string            `json:"projectTitle"`
	Kind            string            `json:"kind"`
	RepoOwner       string            `json:"repoOwner"`
	RepoName        string            `json:"repoName"`
	IssueNumber     *int              `json:"issueNumber"`
	URL             string            `json:"url"`
	Title           string            `json:"title"`
	IssueState      string            `json:"issueState"`
	StateReason     string            `json:"stateReason"`
	StatusOption    string            `json:"statusOption"`
	State           string            `json:"state"`
	Priority        string            `json:"priority"`
	Type            string            `json:"type"`
	Assignees       []string          `json:"assignees"`
	Labels          []string          `json:"labels"`
	Fields          map[string]string `json:"fields"`
	ParentRef       string            `json:"parentRef"`
	Archived        bool              `json:"archived"`
	Removed         bool              `json:"removed"`
	BlockedByOpen   int               `json:"blockedByOpen"`
	GithubUpdatedAt *time.Time        `json:"githubUpdatedAt"`
	UpdatedAt       time.Time         `json:"updatedAt"`

	// The ticket's contract, kept locally.
	Objective       string  `json:"objective"`
	SuccessCriteria string  `json:"successCriteria"`
	AcceptanceTest  string  `json:"acceptanceTest"`
	Context         string  `json:"context"`
	WorkStreamID    *string `json:"workStreamId"`

	// Where the ticket is in its workflow.
	WorkflowName   string     `json:"workflowName"`
	WorkflowStatus string     `json:"workflowStatus"`
	CurrentPhase   string     `json:"currentPhase"`
	PhaseStatus    string     `json:"phaseStatus"`
	PhaseAttemptID *string    `json:"phaseAttemptId"`
	BlockedReason  string     `json:"blockedReason"`
	StartedAt      *time.Time `json:"startedAt"`

	// The ticket's branch and its worktree, once the dispatcher has made one.
	Branch       string `json:"branch"`
	WorktreePath string `json:"worktreePath"`
	// OpenQuestions counts escalations waiting for the operator's answer.
	OpenQuestions int `json:"openQuestions"`
	// The ticket's pull request, once daftpunk opened or found it.
	PRNumber *int   `json:"prNumber"`
	PRURL    string `json:"prUrl"`
	// For a ticket created in daftpunk: the Before and After parts of its issue body, and where
	// filing it as an issue stands.
	Before    string `json:"before"`
	After     string `json:"after"`
	FileState string `json:"fileState"`
	FileError string `json:"fileError"`
}

// TicketDetail adds the body, phase outputs, and both directions of the dependency graph.
type TicketDetail struct {
	Ticket
	Body      string         `json:"body"`
	Outputs   map[string]any `json:"outputs"`
	BlockedBy []Dependency   `json:"blockedBy"`
	Blocks    []Dependency   `json:"blocks"`
}

const ticketCols = `t.id::text, t.project_id::text, p.title, t.kind, t.repo_owner, t.repo_name, t.issue_number, t.url, t.title,
	t.issue_state, t.state_reason, t.status_option, t.state, t.priority, t.type, t.assignees, t.labels, t.fields,
	t.parent_ref, t.archived, t.removed_at IS NOT NULL,
	(SELECT count(*) FROM ticket_dependencies d WHERE d.ticket_id = t.id AND d.blocker_state <> 'closed'),
	t.github_updated_at, t.updated_at, t.objective, t.success_criteria, t.acceptance_test, t.context,
	t.work_stream_id::text, coalesce((SELECT w.name FROM workflow_versions v JOIN workflows w ON w.id = v.workflow_id
		WHERE v.id = t.workflow_version_id), ''), t.workflow_status, t.current_phase, t.phase_status,
	t.phase_attempt_id::text, t.blocked_reason, t.started_at, t.branch,
	coalesce((SELECT w.path FROM ticket_worktrees w WHERE w.ticket_id = t.id AND w.removed_at IS NULL), ''),
	(SELECT count(*) FROM escalations e WHERE e.ticket_id = t.id AND e.answered_at IS NULL), t.pr_number, t.pr_url,
	t.before_text, t.after_text, t.file_state, t.file_error`

func scanTicket(row pgx.Row, extra ...any) (Ticket, error) {
	var t Ticket
	var fields []byte
	dest := []any{&t.ID, &t.ProjectID, &t.ProjectTitle, &t.Kind, &t.RepoOwner, &t.RepoName, &t.IssueNumber, &t.URL,
		&t.Title, &t.IssueState, &t.StateReason, &t.StatusOption, &t.State, &t.Priority, &t.Type, &t.Assignees,
		&t.Labels, &fields, &t.ParentRef, &t.Archived, &t.Removed, &t.BlockedByOpen, &t.GithubUpdatedAt, &t.UpdatedAt,
		&t.Objective, &t.SuccessCriteria, &t.AcceptanceTest, &t.Context, &t.WorkStreamID, &t.WorkflowName,
		&t.WorkflowStatus, &t.CurrentPhase, &t.PhaseStatus, &t.PhaseAttemptID, &t.BlockedReason, &t.StartedAt,
		&t.Branch, &t.WorktreePath, &t.OpenQuestions, &t.PRNumber, &t.PRURL, &t.Before, &t.After, &t.FileState, &t.FileError}
	err := row.Scan(append(dest, extra...)...)
	t.Fields = map[string]string{}
	_ = json.Unmarshal(fields, &t.Fields)
	return t, err
}

// TicketFilter narrows a ticket list. Every field is optional.
type TicketFilter struct {
	ProjectID string
	State     string
	Kind      string
	Query     string // matched against title, repository, number, and labels
	// Removed includes tickets whose item left the project.
	Removed bool
	Limit   int
}

func (s *Service) ListTickets(ctx context.Context, f TicketFilter) ([]Ticket, error) {
	if f.State != "" && !ValidState(f.State) {
		return nil, &InputError{Msg: fmt.Sprintf("state must be one of %s", strings.Join(States, ", "))}
	}
	if f.Kind != "" && f.Kind != "issue" && f.Kind != "draft" && f.Kind != "local" {
		return nil, &InputError{Msg: `kind must be "issue", "draft", or "local"`}
	}
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 500
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+ticketCols+` FROM tickets t JOIN projects p ON p.id = t.project_id
		WHERE p.followed
			AND ($1 = '' OR t.project_id::text = $1)
			AND ($2 = '' OR t.state = $2)
			AND ($3 = '' OR t.kind = $3)
			AND ($4 = '' OR t.title ILIKE '%' || $4 || '%' OR (t.repo_owner || '/' || t.repo_name) ILIKE '%' || $4 || '%'
				OR t.issue_number::text = ltrim($4, '#') OR array_to_string(t.labels, ' ') ILIKE '%' || $4 || '%')
			AND ($5 OR t.removed_at IS NULL)
		ORDER BY (t.state = 'closed'), t.priority, t.kind, t.issue_number NULLS LAST, t.title
		LIMIT $6`, f.ProjectID, f.State, f.Kind, strings.TrimSpace(f.Query), f.Removed, f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Ticket{}
	for rows.Next() {
		t, err := scanTicket(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Service) GetTicket(ctx context.Context, id string) (TicketDetail, error) {
	var d TicketDetail
	var outputs []byte
	row := s.Pool.QueryRow(ctx, `SELECT `+ticketCols+`, t.body, t.outputs FROM tickets t JOIN projects p ON p.id = t.project_id
		WHERE t.id::text = $1`, id)
	t, err := scanTicket(row, &d.Body, &outputs)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	d.Ticket = t
	d.Outputs = map[string]any{}
	_ = json.Unmarshal(outputs, &d.Outputs)

	d.BlockedBy, err = s.deps(ctx, `SELECT d.blocker_owner, d.blocker_repo, d.blocker_number, d.blocker_state,
		d.blocker_title, d.blocker_ticket_id::text FROM ticket_dependencies d WHERE d.ticket_id::text = $1
		ORDER BY d.blocker_owner, d.blocker_repo, d.blocker_number`, id)
	if err != nil {
		return d, err
	}
	d.Blocks, err = s.deps(ctx, `SELECT t.repo_owner, t.repo_name, t.issue_number, t.issue_state, t.title, t.id::text
		FROM ticket_dependencies d JOIN tickets t ON t.id = d.ticket_id
		WHERE d.blocker_ticket_id::text = $1 AND t.issue_number IS NOT NULL
		ORDER BY t.repo_owner, t.repo_name, t.issue_number`, id)
	return d, err
}

func (s *Service) deps(ctx context.Context, sql, id string) ([]Dependency, error) {
	rows, err := s.Pool.Query(ctx, sql, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Dependency{}
	for rows.Next() {
		var d Dependency
		if err := rows.Scan(&d.Owner, &d.Repo, &d.Number, &d.State, &d.Title, &d.TicketID); err != nil {
			return nil, err
		}
		d.URL = fmt.Sprintf("https://github.com/%s/%s/issues/%d", d.Owner, d.Repo, d.Number)
		out = append(out, d)
	}
	return out, rows.Err()
}
