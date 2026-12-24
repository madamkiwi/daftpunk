// Package ghsync copies followed GitHub Projects into daftpunk: each project becomes a project
// row, and each issue or draft item on it becomes a ticket. It only reads GitHub in this stage;
// the outbound half (filing issues, moving Status, closing) arrives in stage 9, each kind of write
// behind its own switch.
//
// The sync runs every github.pollSeconds (60 by default), right after the followed list changes,
// and on demand. GitHub is the source of truth for everything copied. A ticket's state is derived
// from the Status field, with one rule above the rest: a closed issue is closed. The state changes
// only when the Status option or the open or closed state differs from what the previous sync
// saw, so an unchanged value never overwrites state daftpunk has moved on (design rule R8).
package ghsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/settings"
	"github.com/madamkiwi/daftpunk/internal/tickets"
)

// Reader is the part of the gh client the sync uses. Both calls only read.
type Reader interface {
	ProjectSnapshot(ctx context.Context, owner string, number int) (*ghcli.Project, error)
	ListProjects(ctx context.Context) ([]ghcli.ProjectSummary, error)
}

type Service struct {
	Pool *pgxpool.Pool
	Gh   Reader
	// Out files local tickets as issues when github.fileIssues is on, and closes finished ones when
	// github.closeIssues is on. Nil means no writes.
	Out      Writer
	Settings *settings.Store
	Log      *slog.Logger

	pass  sync.Mutex // one sync pass at a time
	mu    sync.Mutex
	state map[string]RefStatus // by "owner/number", lower case
	nudge chan struct{}
	stop  context.CancelFunc
	wg    sync.WaitGroup
}

// RefStatus is the outcome of the last attempt to read one followed project. It also covers a
// project that has never been read successfully, which has no project row yet.
type RefStatus struct {
	Owner       string     `json:"owner"`
	Number      int        `json:"number"`
	LastAttempt *time.Time `json:"lastAttempt"`
	Error       string     `json:"error"`
}

func refKey(owner string, number int) string {
	return fmt.Sprintf("%s/%d", strings.ToLower(owner), number)
}

func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

func (s *Service) init() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == nil {
		s.state = map[string]RefStatus{}
		s.nudge = make(chan struct{}, 1)
	}
}

// Start runs the poller until Stop. A change to the followed list syncs straight away.
func (s *Service) Start(parent context.Context) {
	s.init()
	ctx, cancel := context.WithCancel(parent)
	s.stop = cancel
	last := ""
	s.Settings.Subscribe(func(cur settings.Settings) {
		b, _ := json.Marshal(cur.GitHub.Projects)
		s.mu.Lock()
		changed := string(b) != last
		last = string(b)
		s.mu.Unlock()
		if changed {
			s.Nudge()
		}
	})
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			if _, err := s.RunOnce(ctx); err != nil && ctx.Err() == nil {
				s.log().Warn("github sync pass failed", "error", err)
			}
			wait := time.Duration(s.Settings.Get().GitHub.PollSeconds) * time.Second
			select {
			case <-ctx.Done():
				return
			case <-s.nudge:
			case <-time.After(wait):
			}
		}
	}()
}

func (s *Service) Stop() {
	if s.stop != nil {
		s.stop()
	}
	s.wg.Wait()
}

// Nudge asks the poller for a pass now.
func (s *Service) Nudge() {
	s.init()
	select {
	case s.nudge <- struct{}{}:
	default:
	}
}

// Statuses reports the last attempt for every followed project, in settings order.
func (s *Service) Statuses() []RefStatus {
	s.init()
	out := []RefStatus{}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.Settings.Get().GitHub.Projects {
		st, ok := s.state[refKey(r.Owner, r.Number)]
		if !ok {
			st = RefStatus{Owner: r.Owner, Number: r.Number}
		}
		out = append(out, st)
	}
	return out
}

// PassResult summarises one pass.
type PassResult struct {
	Projects int `json:"projects"`
	Failed   int `json:"failed"`
	Changed  int `json:"changed"`
	// Filed counts local tickets filed as issues on this pass.
	Filed int `json:"filed"`
	// Closed counts issues closed on this pass because their workflow finished.
	Closed int `json:"closed"`
}

// RunOnce syncs every followed project and marks the rest as no longer followed. One project
// failing does not stop the others; its error is kept on its status and its project row.
func (s *Service) RunOnce(ctx context.Context) (PassResult, error) {
	s.init()
	s.pass.Lock()
	defer s.pass.Unlock()
	refs := s.Settings.Get().GitHub.Projects
	var res PassResult

	owners, numbers := make([]string, 0, len(refs)), make([]int32, 0, len(refs))
	for _, r := range refs {
		owners, numbers = append(owners, strings.ToLower(r.Owner)), append(numbers, int32(r.Number))
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE projects SET followed = false, updated_at = now()
		WHERE followed AND (lower(owner), number) NOT IN (SELECT * FROM unnest($1::text[], $2::int[]))`,
		owners, numbers); err != nil {
		return res, err
	}

	for _, r := range refs {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		res.Projects++
		changed, err := s.SyncProject(ctx, r.Owner, r.Number)
		now := time.Now()
		st := RefStatus{Owner: r.Owner, Number: r.Number, LastAttempt: &now}
		if err != nil {
			res.Failed++
			st.Error = err.Error()
			s.log().Warn("github project sync failed", "project", refKey(r.Owner, r.Number), "error", err)
			_, _ = s.Pool.Exec(ctx, `UPDATE projects SET sync_error = $3, updated_at = now()
				WHERE lower(owner) = lower($1) AND number = $2`, r.Owner, r.Number, truncate(err.Error(), 1000))
		}
		res.Changed += changed
		s.mu.Lock()
		s.state[refKey(r.Owner, r.Number)] = st
		s.mu.Unlock()
	}
	filed, err := s.FilePending(ctx)
	res.Filed = filed
	if err != nil {
		s.log().Warn("filing tickets as issues failed", "error", err)
	}
	// Status comments go first, so a workflow that finished quickly still gets its start comment
	// before its issue is closed.
	if err := s.PostStatus(ctx); err != nil {
		s.log().Warn("commenting on issues failed", "error", err)
	}
	if err := s.SetStatusLabels(ctx); err != nil {
		s.log().Warn("setting status labels failed", "error", err)
	}
	closed, err := s.CloseFinished(ctx)
	res.Closed = closed
	if err != nil {
		s.log().Warn("closing finished issues failed", "error", err)
	}
	return res, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// existing is what the previous sync stored for one item.
type existing struct {
	id, fingerprint, state, statusSeen, issueStateSeen string
	removed                                            bool
	statusLabels                                       []string
}

// copied is everything a ticket copies from GitHub. Its hash is the ticket's fingerprint.
type copied struct {
	Kind        string            `json:"kind"`
	IssueNodeID string            `json:"issueNodeId"`
	Owner       string            `json:"owner"`
	Repo        string            `json:"repo"`
	Number      int               `json:"number"`
	URL         string            `json:"url"`
	Title       string            `json:"title"`
	Body        string            `json:"body"`
	IssueState  string            `json:"issueState"`
	StateReason string            `json:"stateReason"`
	Status      string            `json:"status"`
	Priority    string            `json:"priority"`
	Type        string            `json:"type"`
	Assignees   []string          `json:"assignees"`
	Labels      []string          `json:"labels"`
	Fields      map[string]string `json:"fields"`
	Parent      string            `json:"parent"`
	Archived    bool              `json:"archived"`
	UpdatedAt   string            `json:"updatedAt"`
	Blockers    []ghcli.Blocker   `json:"blockers"`
}

func toCopied(it ghcli.ProjectItem) (copied, bool) {
	// The labels daftpunk sets itself are not part of the ticket (design rule R8); see splitStatusLabels.
	labels, _ := splitStatusLabels(it.Labels)
	c := copied{Title: it.Title, Body: it.Body, Fields: it.Fields, Archived: it.Archived,
		Assignees: nonNil(it.Assignees), Labels: nonNil(labels)}
	if c.Fields == nil {
		c.Fields = map[string]string{}
	}
	switch it.Type {
	case "ISSUE":
		c.Kind, c.IssueNodeID, c.Owner, c.Repo, c.Number, c.URL = "issue", it.IssueID, it.Owner, it.Repo, it.Number, it.URL
		c.IssueState, c.StateReason, c.Parent, c.UpdatedAt = strings.ToLower(it.State), it.StateReason, it.Parent, it.UpdatedAt
		c.Blockers = it.BlockedBy
	case "DRAFT_ISSUE":
		c.Kind = "draft"
	default:
		// Pull requests and items gh cannot read are not tickets.
		return c, false
	}
	c.Status = fieldCI(it.Fields, "Status")
	c.Priority = Priority(fieldCI(it.Fields, "Priority"), c.Labels)
	c.Type = Type(it.IssueType, c.Labels)
	return c, true
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func fieldCI(fields map[string]string, name string) string {
	if v, ok := fields[name]; ok {
		return v
	}
	for k, v := range fields {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func fingerprint(c copied) string {
	b, _ := json.Marshal(c) // map keys marshal in sorted order, so the hash is stable
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:12])
}

// SyncProject reads one project and applies it in a single transaction. It returns how many
// tickets were created, changed, or removed.
func (s *Service) SyncProject(ctx context.Context, owner string, number int) (int, error) {
	p, err := s.Gh.ProjectSnapshot(ctx, owner, number)
	if err != nil {
		return 0, err
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	opts, _ := json.Marshal(p.StatusOptions)
	if p.StatusOptions == nil {
		opts = []byte("[]")
	}
	var projectID string
	var stateMapRaw []byte
	err = tx.QueryRow(ctx, `INSERT INTO projects (github_id, owner, owner_type, number, title, url, closed, followed,
			status_field_id, status_options, last_synced_at, sync_error)
		VALUES ($1, $2, $3, $4, $5, $6, $7, true, $8, $9, now(), '')
		ON CONFLICT (github_id) DO UPDATE SET owner = EXCLUDED.owner, owner_type = EXCLUDED.owner_type,
			number = EXCLUDED.number, title = EXCLUDED.title, url = EXCLUDED.url, closed = EXCLUDED.closed,
			followed = true, status_field_id = EXCLUDED.status_field_id, status_options = EXCLUDED.status_options,
			last_synced_at = now(), sync_error = ''
		RETURNING id::text, state_map`,
		p.ID, owner, p.OwnerType, number, p.Title, p.URL, p.Closed, p.StatusFieldID, opts).Scan(&projectID, &stateMapRaw)
	if err != nil {
		return 0, fmt.Errorf("store project: %w", err)
	}
	stateMap := map[string]string{}
	_ = json.Unmarshal(stateMapRaw, &stateMap)

	prev := map[string]existing{}
	rows, err := tx.Query(ctx, `SELECT item_id, id::text, fingerprint, state, status_seen, issue_state_seen,
		removed_at IS NOT NULL, status_labels_seen FROM tickets WHERE project_id = $1`, projectID)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var item string
		var e existing
		if err := rows.Scan(&item, &e.id, &e.fingerprint, &e.state, &e.statusSeen, &e.issueStateSeen, &e.removed, &e.statusLabels); err != nil {
			rows.Close()
			return 0, err
		}
		prev[item] = e
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	changed := 0
	seen := []string{}
	for _, it := range p.Items {
		c, ok := toCopied(it)
		if !ok {
			continue
		}
		seen = append(seen, it.ID)
		fp := fingerprint(c)
		e, had := prev[it.ID]

		_, statusSeen := splitStatusLabels(it.Labels)
		// What the issue shows is stored on its own, even when nothing else changed.
		if had && !slices.Equal(statusSeen, e.statusLabels) {
			if _, err := tx.Exec(ctx, `UPDATE tickets SET status_labels_seen = $2 WHERE id = $1::uuid`, e.id, statusSeen); err != nil {
				return 0, err
			}
		}

		state := e.state
		if !had || c.Status != e.statusSeen || c.IssueState != e.issueStateSeen {
			state = TicketState(c.IssueState, c.Status, stateMap)
		}
		if had && !e.removed && e.fingerprint == fp && e.state == state {
			continue // nothing new; leave the row alone so no event is sent
		}
		changed++

		fields, _ := json.Marshal(c.Fields)
		var number any
		if c.Number > 0 {
			number = c.Number
		}
		var updated any
		if t, err := time.Parse(time.RFC3339, c.UpdatedAt); err == nil {
			updated = t
		}
		var ticketID string
		err := tx.QueryRow(ctx, `INSERT INTO tickets (project_id, item_id, kind, issue_node_id, repo_owner, repo_name,
				issue_number, url, title, body, issue_state, state_reason, status_option, state, priority, type,
				assignees, labels, fields, parent_ref, status_seen, issue_state_seen, fingerprint, archived,
				removed_at, github_updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
				$13, $11, $21, $22, NULL, $23)
			ON CONFLICT (project_id, item_id) DO UPDATE SET kind = EXCLUDED.kind, issue_node_id = EXCLUDED.issue_node_id,
				repo_owner = EXCLUDED.repo_owner, repo_name = EXCLUDED.repo_name, issue_number = EXCLUDED.issue_number,
				url = EXCLUDED.url, title = EXCLUDED.title, body = EXCLUDED.body, issue_state = EXCLUDED.issue_state,
				state_reason = EXCLUDED.state_reason, status_option = EXCLUDED.status_option,
				priority = EXCLUDED.priority, type = EXCLUDED.type, assignees = EXCLUDED.assignees,
				labels = EXCLUDED.labels, fields = EXCLUDED.fields, parent_ref = EXCLUDED.parent_ref,
				status_seen = EXCLUDED.status_seen, issue_state_seen = EXCLUDED.issue_state_seen,
				fingerprint = EXCLUDED.fingerprint, archived = EXCLUDED.archived, removed_at = NULL,
				github_updated_at = EXCLUDED.github_updated_at, updated_at = now()
			RETURNING id::text`,
			projectID, it.ID, c.Kind, c.IssueNodeID, c.Owner, c.Repo, number, c.URL, c.Title, c.Body, c.IssueState,
			c.StateReason, c.Status, state, c.Priority, c.Type, c.Assignees, c.Labels, fields, c.Parent, fp,
			c.Archived, updated).Scan(&ticketID)
		if err != nil {
			return 0, fmt.Errorf("store ticket for item %s: %w", it.ID, err)
		}
		if !had && len(statusSeen) > 0 {
			if _, err := tx.Exec(ctx, `UPDATE tickets SET status_labels_seen = $2 WHERE id = $1::uuid`, ticketID, statusSeen); err != nil {
				return 0, err
			}
		}
		// A new ticket is created in its mapped state. An existing ticket's state changes only
		// through the state machine, which records the change and, for a close, the same closed
		// event as every other route (design rule R6).
		detail := map[string]any{"status": c.Status, "issueState": c.IssueState}
		if !had {
			if err := tickets.Record(ctx, tx, ticketID, "imported", "", state, tickets.SourceGitHub, detail); err != nil {
				return 0, err
			}
		} else if state != e.state {
			if _, err := tickets.Transition(ctx, tx, ticketID, state, tickets.SourceGitHub, detail); err != nil {
				return 0, fmt.Errorf("change state of ticket for item %s: %w", it.ID, err)
			}
		}
		if had && e.fingerprint == fp {
			continue // only the state or the removal mark changed; the blockers are the same
		}
		if _, err := tx.Exec(ctx, `DELETE FROM ticket_dependencies WHERE ticket_id = $1`, ticketID); err != nil {
			return 0, err
		}
		for _, b := range c.Blockers {
			if _, err := tx.Exec(ctx, `INSERT INTO ticket_dependencies (ticket_id, blocker_owner, blocker_repo,
					blocker_number, blocker_state, blocker_title) VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
				ticketID, b.Owner, b.Repo, b.Number, strings.ToLower(b.State), b.Title); err != nil {
				return 0, err
			}
		}
	}

	// Items that left the project keep their ticket, marked as removed. A ticket filed in the last
	// ten minutes is left alone: GitHub's project listing can lag behind a new item.
	tag, err := tx.Exec(ctx, `UPDATE tickets SET removed_at = now(), updated_at = now()
		WHERE project_id = $1 AND removed_at IS NULL AND kind <> 'local' AND NOT (item_id = ANY($2))
			AND (filed_at IS NULL OR filed_at < now() - interval '10 minutes')`, projectID, seen)
	if err != nil {
		return 0, err
	}
	changed += int(tag.RowsAffected())

	if err := refreshRepos(ctx, tx, projectID); err != nil {
		return 0, err
	}
	if err := linkBlockers(ctx, tx); err != nil {
		return 0, err
	}
	return changed, tx.Commit(ctx)
}

// refreshRepos recounts the project's repositories and picks the primary one when the operator
// has not chosen it: the repository with the most issues, then by name.
func refreshRepos(ctx context.Context, tx pgx.Tx, projectID string) error {
	type repo struct {
		owner, name string
		count       int
	}
	rows, err := tx.Query(ctx, `SELECT repo_owner, repo_name, count(*) FROM tickets
		WHERE project_id = $1 AND kind = 'issue' AND removed_at IS NULL GROUP BY 1, 2`, projectID)
	if err != nil {
		return err
	}
	var repos []repo
	for rows.Next() {
		var r repo
		if err := rows.Scan(&r.owner, &r.name, &r.count); err != nil {
			rows.Close()
			return err
		}
		repos = append(repos, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	sort.Slice(repos, func(i, j int) bool {
		if repos[i].count != repos[j].count {
			return repos[i].count > repos[j].count
		}
		return repos[i].owner+"/"+repos[i].name < repos[j].owner+"/"+repos[j].name
	})
	owners, names := []string{}, []string{}
	for _, r := range repos {
		owners, names = append(owners, r.owner), append(names, r.name)
		if _, err := tx.Exec(ctx, `INSERT INTO project_repos (project_id, repo_owner, repo_name, issue_count)
			VALUES ($1, $2, $3, $4) ON CONFLICT (project_id, repo_owner, repo_name) DO UPDATE
			SET issue_count = EXCLUDED.issue_count WHERE project_repos.issue_count <> EXCLUDED.issue_count`,
			projectID, r.owner, r.name, r.count); err != nil {
			return err
		}
	}
	// A repository with no issues left goes, unless the operator chose it as primary.
	if _, err := tx.Exec(ctx, `DELETE FROM project_repos WHERE project_id = $1 AND NOT primary_chosen
		AND (repo_owner, repo_name) NOT IN (SELECT * FROM unnest($2::text[], $3::text[]))`,
		projectID, owners, names); err != nil {
		return err
	}
	var chosen bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM project_repos WHERE project_id = $1 AND primary_chosen)`,
		projectID).Scan(&chosen); err != nil {
		return err
	}
	if chosen || len(repos) == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, `UPDATE project_repos SET is_primary = (repo_owner = $2 AND repo_name = $3)
		WHERE project_id = $1 AND is_primary IS DISTINCT FROM (repo_owner = $2 AND repo_name = $3)`,
		projectID, repos[0].owner, repos[0].name)
	return err
}

// linkBlockers points each dependency at the ticket for its blocking issue, when that issue is a
// ticket on any followed project.
func linkBlockers(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `UPDATE ticket_dependencies d SET blocker_ticket_id = (
			SELECT t.id FROM tickets t WHERE t.kind = 'issue' AND lower(t.repo_owner) = lower(d.blocker_owner)
				AND lower(t.repo_name) = lower(d.blocker_repo) AND t.issue_number = d.blocker_number
			ORDER BY t.removed_at IS NULL DESC, t.created_at LIMIT 1)
		WHERE blocker_ticket_id IS DISTINCT FROM (
			SELECT t.id FROM tickets t WHERE t.kind = 'issue' AND lower(t.repo_owner) = lower(d.blocker_owner)
				AND lower(t.repo_name) = lower(d.blocker_repo) AND t.issue_number = d.blocker_number
			ORDER BY t.removed_at IS NULL DESC, t.created_at LIMIT 1)`)
	return err
}

// ErrNotFound is returned for an unknown project or ticket.
var ErrNotFound = errors.New("not found")

// InputError is a request the caller can fix.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }
