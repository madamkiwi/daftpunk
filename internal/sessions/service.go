package sessions

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
)

var (
	ErrNotFound     = errors.New("session not found")
	ErrLinkNotFound = errors.New("no operator link to that pull request or issue on this session")
)

// InputError is a request the caller can fix.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

type Session struct {
	ID             string     `json:"id"`
	ParentID       string     `json:"parentId"`
	Origin         string     `json:"origin"`
	TranscriptPath string     `json:"transcriptPath"`
	Cwd            string     `json:"cwd"`
	RepoOwner      string     `json:"repoOwner"`
	RepoName       string     `json:"repoName"`
	Branch         string     `json:"branch"`
	Model          string     `json:"model"`
	Entrypoint     string     `json:"entrypoint"`
	Version        string     `json:"version"`
	Title          string     `json:"title"`
	StartedAt      *time.Time `json:"startedAt"`
	LastActivityAt *time.Time `json:"lastActivityAt"`
	Prompts        int        `json:"prompts"`
	Messages       int        `json:"messages"`
	ToolCalls      int        `json:"toolCalls"`
	Usage          Usage      `json:"usage"`
	RunID          *string    `json:"runId"`
	Subagents      int        `json:"subagents"`
	Links          []Link     `json:"links"`
}

type Link struct {
	RepoOwner string    `json:"repoOwner"`
	RepoName  string    `json:"repoName"`
	Number    int       `json:"number"`
	Kind      string    `json:"kind"`
	Source    string    `json:"source"`
	Inferred  bool      `json:"inferred"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"createdAt"`
}

type PromptRow struct {
	Position int        `json:"position"`
	Text     string     `json:"text"`
	SentAt   *time.Time `json:"sentAt"`
}

// Detail is one session with its prompts and its subagent sessions.
type Detail struct {
	Session
	PromptList   []PromptRow `json:"promptList"`
	SubagentList []Session   `json:"subagentList"`
}

type Service struct {
	Pool      *pgxpool.Pool
	Collector *Collector

	stop context.CancelFunc
	wg   sync.WaitGroup
}

// Start runs the collector until Stop is called. It only ever reads transcripts.
func (s *Service) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	s.stop = cancel
	s.Collector.Start(ctx, &s.wg)
}

// Stop ends the collector and waits for a pass in progress to finish.
func (s *Service) Stop() {
	if s.stop != nil {
		s.stop()
	}
	s.wg.Wait()
}

// Filter narrows a session list. Every field is optional.
type Filter struct {
	Origin   string
	Repo     string // owner/repo
	Linked   string // a pull request or issue address, or owner/repo#number
	Query    string // matched against title, branch, and folder
	Subagent bool   // include subagent sessions
	Limit    int
}

const sessionCols = `s.id, s.parent_id, s.origin, s.transcript_path, s.cwd, s.repo_owner, s.repo_name, s.branch, s.model,
	s.entrypoint, s.version, s.title, s.started_at, s.last_activity_at, s.prompts, s.messages, s.tool_calls,
	s.input_tokens, s.output_tokens, s.cache_read_tokens, s.cache_write_tokens, s.run_id::text,
	(SELECT count(*) FROM sessions c WHERE c.parent_id = s.id)`

func scan(row pgx.Row) (Session, error) {
	var s Session
	err := row.Scan(&s.ID, &s.ParentID, &s.Origin, &s.TranscriptPath, &s.Cwd, &s.RepoOwner, &s.RepoName, &s.Branch,
		&s.Model, &s.Entrypoint, &s.Version, &s.Title, &s.StartedAt, &s.LastActivityAt, &s.Prompts, &s.Messages,
		&s.ToolCalls, &s.Usage.Input, &s.Usage.Output, &s.Usage.CacheRead, &s.Usage.CacheWrite, &s.RunID, &s.Subagents)
	s.Links = []Link{}
	return s, err
}

func (s *Service) List(ctx context.Context, f Filter) ([]Session, error) {
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	var owner, repo string
	if f.Repo != "" {
		o, r, ok := strings.Cut(f.Repo, "/")
		if !ok || o == "" || r == "" {
			return nil, &InputError{Msg: "repo must be owner/repo"}
		}
		owner, repo = strings.ToLower(o), strings.ToLower(r)
	}
	var link *Ref
	if f.Linked != "" {
		r, err := parseTarget(f.Linked)
		if err != nil {
			return nil, err
		}
		link = &r
	}
	if f.Origin != "" {
		if _, ok := originRank[f.Origin]; !ok {
			return nil, &InputError{Msg: "origin must be interactive, automation, dispatched, or subagent"}
		}
	}
	args := []any{f.Origin, owner, repo, f.Query, f.Subagent || f.Origin == "subagent", f.Limit}
	linkCond := "TRUE"
	if link != nil {
		args = append(args, strings.ToLower(link.Owner), strings.ToLower(link.Repo), link.Number)
		linkCond = `EXISTS (SELECT 1 FROM session_links l WHERE l.session_id = s.id AND l.repo_owner = $7
			AND l.repo_name = $8 AND l.number = $9)`
	}
	rows, err := s.Pool.Query(ctx, "SELECT "+sessionCols+` FROM sessions s
		WHERE ($1 = '' OR s.origin = $1) AND ($2 = '' OR (s.repo_owner = $2 AND s.repo_name = $3))
		  AND ($4 = '' OR s.title ILIKE '%' || $4 || '%' OR s.branch ILIKE '%' || $4 || '%' OR s.cwd ILIKE '%' || $4 || '%')
		  AND ($5 OR s.parent_id = '') AND `+linkCond+`
		ORDER BY s.last_activity_at DESC NULLS LAST LIMIT $6`, args...)
	if err != nil {
		return nil, err
	}
	var out []Session
	for rows.Next() {
		ss, err := scan(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, ss)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if out == nil {
		out = []Session{}
	}
	return out, s.attachLinks(ctx, out)
}

func (s *Service) attachLinks(ctx context.Context, list []Session) error {
	if len(list) == 0 {
		return nil
	}
	ids := make([]string, len(list))
	idx := map[string]int{}
	for i, ss := range list {
		ids[i] = ss.ID
		idx[ss.ID] = i
	}
	rows, err := s.Pool.Query(ctx, `SELECT session_id, repo_owner, repo_name, number, kind, source, inferred, created_at
		FROM session_links WHERE session_id = ANY($1) ORDER BY inferred, created_at`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var l Link
		if err := rows.Scan(&id, &l.RepoOwner, &l.RepoName, &l.Number, &l.Kind, &l.Source, &l.Inferred, &l.CreatedAt); err != nil {
			return err
		}
		l.URL = linkURL(l)
		list[idx[id]].Links = append(list[idx[id]].Links, l)
	}
	return rows.Err()
}

func linkURL(l Link) string {
	path := "pull"
	if l.Kind == "issue" || l.Kind == "reference" {
		path = "issues" // GitHub redirects an issues address to the pull request when it is one
	}
	return "https://github.com/" + l.RepoOwner + "/" + l.RepoName + "/" + path + "/" + strconv.Itoa(l.Number)
}

func (s *Service) Get(ctx context.Context, id string) (Detail, error) {
	ss, err := scan(s.Pool.QueryRow(ctx, "SELECT "+sessionCols+" FROM sessions s WHERE s.id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Detail{}, ErrNotFound
	}
	if err != nil {
		return Detail{}, err
	}
	one := []Session{ss}
	if err := s.attachLinks(ctx, one); err != nil {
		return Detail{}, err
	}
	d := Detail{Session: one[0], PromptList: []PromptRow{}, SubagentList: []Session{}}
	rows, err := s.Pool.Query(ctx, `SELECT position, text, sent_at FROM session_prompts WHERE session_id = $1 ORDER BY position`, id)
	if err != nil {
		return Detail{}, err
	}
	for rows.Next() {
		var p PromptRow
		if err := rows.Scan(&p.Position, &p.Text, &p.SentAt); err != nil {
			rows.Close()
			return Detail{}, err
		}
		d.PromptList = append(d.PromptList, p)
	}
	rows.Close()
	rows, err = s.Pool.Query(ctx, "SELECT "+sessionCols+" FROM sessions s WHERE s.parent_id = $1 ORDER BY s.started_at", id)
	if err != nil {
		return Detail{}, err
	}
	for rows.Next() {
		c, err := scan(rows)
		if err != nil {
			rows.Close()
			return Detail{}, err
		}
		d.SubagentList = append(d.SubagentList, c)
	}
	rows.Close()
	return d, rows.Err()
}

// AddLink records the operator's own link from a session to a pull request or issue. It is
// marked as made by the operator, not inferred, and replaces an inferred link to the same target.
func (s *Service) AddLink(ctx context.Context, id, target string) (Detail, error) {
	r, err := parseTarget(target)
	if err != nil {
		return Detail{}, err
	}
	var exists bool
	if err := s.Pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1)", id).Scan(&exists); err != nil {
		return Detail{}, err
	}
	if !exists {
		return Detail{}, ErrNotFound
	}
	if err := addLink(ctx, s.Pool, id, r, "operator"); err != nil {
		return Detail{}, err
	}
	return s.Get(ctx, id)
}

// RemoveLink removes a link the operator made. Inferred and daftpunk links are not removable:
// they would be found again on the next pass.
func (s *Service) RemoveLink(ctx context.Context, id, target string) (Detail, error) {
	r, err := parseTarget(target)
	if err != nil {
		return Detail{}, err
	}
	tag, err := s.Pool.Exec(ctx, `DELETE FROM session_links WHERE session_id = $1 AND repo_owner = lower($2)
		AND repo_name = lower($3) AND number = $4 AND source = 'operator'`, id, r.Owner, r.Repo, r.Number)
	if err != nil {
		return Detail{}, err
	}
	if tag.RowsAffected() == 0 {
		if _, err := s.Get(ctx, id); err != nil {
			return Detail{}, err
		}
		return Detail{}, ErrLinkNotFound
	}
	return s.Get(ctx, id)
}

// parseTarget accepts a pull request or issue address, or owner/repo#number.
func parseTarget(t string) (Ref, error) {
	t = strings.TrimSpace(t)
	if refs := FindRefs(t); len(refs) == 1 {
		return refs[0], nil
	}
	if ref, err := ghcli.ParsePRRef(t); err == nil {
		return Ref{Owner: ref.Owner, Repo: ref.Repo, Number: ref.Number, Kind: "pull_request"}, nil
	}
	return Ref{}, &InputError{Msg: "give a pull request or issue address, or owner/repo#number"}
}
