package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
)

// DaftpunkEntrypoint is the entrypoint daftpunk's own Claude Code runs report, through the
// CLAUDE_CODE_ENTRYPOINT environment variable, so their transcripts are recognised as dispatched.
const DaftpunkEntrypoint = "daftpunk"

// Origins, lowest rank first. A session's origin only ever moves up this list.
var originRank = map[string]int{"interactive": 0, "automation": 1, "dispatched": 2, "subagent": 3}

// maxReadPerPass bounds how much of one file a single pass reads, so a very large transcript is
// indexed over several passes instead of holding up every other file.
const maxReadPerPass = 64 << 20

type Collector struct {
	Pool     *pgxpool.Pool
	Dir      string // the Claude projects folder
	GitBin   string
	Log      *slog.Logger
	Interval time.Duration

	mu    sync.Mutex // one pass at a time
	repos map[string][2]string
	last  *PassStats
}

// PassStats reports one collector pass.
type PassStats struct {
	At       time.Time `json:"at"`
	Files    int       `json:"files"`
	Read     int       `json:"read"`
	Bytes    int64     `json:"bytes"`
	Sessions int       `json:"sessions"`
	Duration string    `json:"duration"`
	Errors   []string  `json:"errors"`
}

// Start runs a pass every Interval (ten seconds by default) until ctx ends.
func (c *Collector) Start(ctx context.Context, wg *sync.WaitGroup) {
	every := c.Interval
	if every <= 0 {
		every = 10 * time.Second
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			if _, err := c.CollectOnce(ctx); err != nil && ctx.Err() == nil {
				c.log().Warn("session collector", "error", err)
			}
			t := time.NewTimer(every)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
}

func (c *Collector) log() *slog.Logger {
	if c.Log == nil {
		return slog.Default()
	}
	return c.Log
}

// Last returns the most recent pass, or nil before the first one.
func (c *Collector) Last() *PassStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

type fileState struct {
	size, offset int64
	mtime        time.Time
	cur          cursor
}

// transcript is one file found under the projects folder.
type transcript struct {
	path      string
	sessionID string
	parentID  string
	subagent  bool
}

// CollectOnce reads every transcript that changed since the last pass.
func (c *Collector) CollectOnce(ctx context.Context) (PassStats, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	start := time.Now()
	st := PassStats{At: start.UTC(), Errors: []string{}}
	files, err := c.find()
	if err != nil {
		return st, err
	}
	st.Files = len(files)
	states, err := c.loadStates(ctx)
	if err != nil {
		return st, err
	}
	touched := map[string]bool{}
	for _, f := range files {
		if ctx.Err() != nil {
			break
		}
		n, err := c.collectFile(ctx, f, states[f.path])
		if err != nil {
			if len(st.Errors) < 20 {
				st.Errors = append(st.Errors, f.path+": "+err.Error())
			}
			continue
		}
		if n > 0 {
			st.Read++
			st.Bytes += n
			touched[f.sessionID] = true
		}
	}
	st.Sessions = len(touched)
	if err := c.linkRuns(ctx); err != nil && len(st.Errors) < 20 {
		st.Errors = append(st.Errors, "link daftpunk runs: "+err.Error())
	}
	st.Duration = time.Since(start).Round(time.Millisecond).String()
	c.last = &st
	return st, nil
}

// find lists main transcripts (<project>/<session>.jsonl) and subagent transcripts
// (<project>/<session>/subagents/<agent>.jsonl).
func (c *Collector) find() ([]transcript, error) {
	var out []transcript
	if _, err := os.Stat(c.Dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	projects, err := os.ReadDir(c.Dir)
	if err != nil {
		return nil, err
	}
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		pdir := filepath.Join(c.Dir, p.Name())
		entries, err := os.ReadDir(pdir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() && strings.HasSuffix(name, ".jsonl") {
				out = append(out, transcript{path: filepath.Join(pdir, name), sessionID: strings.TrimSuffix(name, ".jsonl")})
				continue
			}
			if !e.IsDir() {
				continue
			}
			subs, err := filepath.Glob(filepath.Join(pdir, name, "subagents", "*.jsonl"))
			if err != nil {
				continue
			}
			for _, s := range subs {
				agent := strings.TrimPrefix(strings.TrimSuffix(filepath.Base(s), ".jsonl"), "agent-")
				out = append(out, transcript{path: s, sessionID: name + ":" + agent, parentID: name, subagent: true})
			}
		}
	}
	return out, nil
}

func (c *Collector) loadStates(ctx context.Context) (map[string]*fileState, error) {
	rows, err := c.Pool.Query(ctx, `SELECT path, size, read_offset, mtime, last_message_id, last_usage FROM session_files`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*fileState{}
	for rows.Next() {
		var path string
		var s fileState
		var mtime *time.Time
		var usage []byte
		if err := rows.Scan(&path, &s.size, &s.offset, &mtime, &s.cur.MessageID, &usage); err != nil {
			return nil, err
		}
		if mtime != nil {
			s.mtime = *mtime
		}
		_ = json.Unmarshal(usage, &s.cur.Usage)
		out[path] = &s
	}
	return out, rows.Err()
}

// collectFile reads the new complete lines of one file and records them. It returns how many
// bytes it consumed.
func (c *Collector) collectFile(ctx context.Context, f transcript, prev *fileState) (int64, error) {
	info, err := os.Stat(f.path)
	if err != nil {
		return 0, err
	}
	size, mtime := info.Size(), info.ModTime().UTC().Truncate(time.Microsecond)
	s := fileState{}
	if prev != nil {
		s = *prev
		if size == s.size && mtime.Equal(s.mtime) {
			return 0, nil // unchanged since the last pass
		}
	}
	rescan := false
	if size < s.offset {
		// The file was rewritten shorter. Read it again from the start; counters are then
		// raised to the new totals, never lowered.
		s = fileState{}
		rescan = true
	}
	if size == s.offset {
		return 0, c.saveState(ctx, f, size, s.offset, mtime, s.cur)
	}
	fh, err := os.Open(f.path)
	if err != nil {
		return 0, err
	}
	defer fh.Close()
	want := size - s.offset
	if want > maxReadPerPass {
		want = maxReadPerPass
	}
	buf := make([]byte, want)
	n, err := fh.ReadAt(buf, s.offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	buf = buf[:n]
	end := strings.LastIndexByte(string(buf), '\n')
	if end < 0 {
		if int64(n) == maxReadPerPass {
			// One line longer than a pass can read: skip it rather than stall on it forever.
			return int64(n), c.saveState(ctx, f, size, s.offset+int64(n), mtime, s.cur)
		}
		return 0, nil // a line still being written; wait for its newline
	}
	data := buf[:end+1]
	cur := s.cur
	ch := parse(data, &cur, f.subagent)
	if err := c.record(ctx, f, ch, rescan); err != nil {
		return 0, err
	}
	// Remember the size only when the whole file was consumed, so a partial read is continued
	// on the next pass even if the file does not change again.
	recordedSize := size
	if s.offset+int64(len(data)) < size {
		recordedSize = -1
	}
	return int64(len(data)), c.saveState(ctx, f, recordedSize, s.offset+int64(len(data)), mtime, cur)
}

func (c *Collector) saveState(ctx context.Context, f transcript, size, offset int64, mtime time.Time, cur cursor) error {
	usage, _ := json.Marshal(cur.Usage)
	_, err := c.Pool.Exec(ctx, `INSERT INTO session_files (path, session_id, size, read_offset, mtime, last_message_id, last_usage)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (path) DO UPDATE SET size = EXCLUDED.size,
		read_offset = EXCLUDED.read_offset, mtime = EXCLUDED.mtime, last_message_id = EXCLUDED.last_message_id,
		last_usage = EXCLUDED.last_usage, updated_at = now()`,
		f.path, f.sessionID, size, offset, mtime, cur.MessageID, usage)
	return err
}

// baseOrigin classifies a session from its own transcript. A daftpunk run found later raises it
// to dispatched.
func baseOrigin(subagent bool, entrypoint string) string {
	e := strings.ToLower(entrypoint)
	switch {
	case subagent:
		return "subagent"
	case e == DaftpunkEntrypoint:
		return "dispatched"
	case strings.HasPrefix(e, "sdk") || strings.Contains(e, "dispatch") || strings.Contains(e, "action") ||
		strings.Contains(e, "automation"):
		return "automation"
	}
	return "interactive"
}

// record writes one chunk: counters only grow, the origin only moves up, and prompts are
// appended in order.
func (c *Collector) record(ctx context.Context, f transcript, ch chunk, rescan bool) error {
	origin := baseOrigin(f.subagent, ch.Entrypoint)
	var first, last *time.Time
	if !ch.First.IsZero() {
		first = &ch.First
	}
	if !ch.Last.IsZero() {
		last = &ch.Last
	}
	title, custom := ch.CustomTitle, ch.CustomTitle != ""
	if !custom {
		title = ch.AITitle
	}
	var repoOwner, repoName string
	err := pgx.BeginFunc(ctx, c.Pool, func(tx pgx.Tx) error {
		// Insert or lock the row.
		if _, err := tx.Exec(ctx, `INSERT INTO sessions (id, parent_id, origin, transcript_path) VALUES ($1, $2, $3, $4)
			ON CONFLICT (id) DO NOTHING`, f.sessionID, f.parentID, origin, f.path); err != nil {
			return err
		}
		var curOrigin, curTitle string
		var prompts int
		if err := tx.QueryRow(ctx, `SELECT origin, title, prompts, repo_owner, repo_name FROM sessions WHERE id = $1 FOR UPDATE`,
			f.sessionID).Scan(&curOrigin, &curTitle, &prompts, &repoOwner, &repoName); err != nil {
			return err
		}
		if originRank[curOrigin] > originRank[origin] {
			origin = curOrigin // never move an origin back down
		}
		switch {
		case custom:
		case title != "" && curTitle == "":
		default:
			title = curTitle // an AI title never replaces one already set
		}

		// Counters: added for a normal pass, raised to the new totals after a rescan.
		counter := func(col string, n int) string {
			if !rescan {
				return col + " = " + col + " + " + itoa(n)
			}
			return col + " = GREATEST(" + col + ", " + itoa(n) + ")"
		}
		counter64 := func(col string, n int64) string {
			if !rescan {
				return col + " = " + col + " + " + itoa64(n)
			}
			return col + " = GREATEST(" + col + ", " + itoa64(n) + ")"
		}
		newPrompts := 0
		for i, p := range ch.Prompts {
			pos := prompts + i
			if rescan {
				pos = i
			}
			var at *time.Time
			if !p.At.IsZero() {
				at = &p.At
			}
			tag, err := tx.Exec(ctx, `INSERT INTO session_prompts (session_id, position, text, sent_at) VALUES ($1, $2, $3, $4)
				ON CONFLICT DO NOTHING`, f.sessionID, pos, p.Text, at)
			if err != nil {
				return err
			}
			newPrompts += int(tag.RowsAffected())
		}
		_, err := tx.Exec(ctx, `UPDATE sessions SET origin = $2, transcript_path = $3,
			cwd = COALESCE(NULLIF($4, ''), cwd), branch = COALESCE(NULLIF($5, ''), branch),
			model = COALESCE(NULLIF($6, ''), model), entrypoint = COALESCE(NULLIF($7, ''), entrypoint),
			version = COALESCE(NULLIF($8, ''), version), title = $9,
			started_at = LEAST(COALESCE(started_at, $10), COALESCE($10, started_at)),
			last_activity_at = GREATEST(COALESCE(last_activity_at, $11), COALESCE($11, last_activity_at)),
			prompts = prompts + $12, `+counter("messages", ch.Messages)+`, `+counter("tool_calls", ch.ToolCalls)+`,
			`+counter64("input_tokens", ch.Usage.Input)+`, `+counter64("output_tokens", ch.Usage.Output)+`,
			`+counter64("cache_read_tokens", ch.Usage.CacheRead)+`, `+counter64("cache_write_tokens", ch.Usage.CacheWrite)+`,
			updated_at = now() WHERE id = $1`,
			f.sessionID, origin, f.path, ch.Cwd, ch.Branch, ch.Model, ch.Entrypoint, ch.Version, title,
			first, last, newPrompts)
		return err
	})
	if err != nil {
		return err
	}

	// The repository: from the working folder's origin, else from a pull request Claude Code
	// recorded creating.
	if repoOwner == "" {
		var cwd string
		_ = c.Pool.QueryRow(ctx, "SELECT cwd FROM sessions WHERE id = $1", f.sessionID).Scan(&cwd)
		repoOwner, repoName = c.repoOf(ctx, cwd)
		if repoOwner == "" && len(ch.PRLinks) > 0 {
			repoOwner, repoName = ch.PRLinks[0].Owner, ch.PRLinks[0].Repo
		}
		if repoOwner != "" {
			if _, err := c.Pool.Exec(ctx, "UPDATE sessions SET repo_owner = $2, repo_name = $3 WHERE id = $1",
				f.sessionID, repoOwner, repoName); err != nil {
				return err
			}
		}
	}

	// Inferred links.
	for _, r := range ch.PRLinks {
		if err := addLink(ctx, c.Pool, f.sessionID, r, "pr_link"); err != nil {
			return err
		}
	}
	for _, r := range ch.PromptRefs {
		if err := addLink(ctx, c.Pool, f.sessionID, r, "prompt"); err != nil {
			return err
		}
	}
	if n, ok := BranchIssue(ch.Branch); ok && repoOwner != "" && !f.subagent {
		if err := addLink(ctx, c.Pool, f.sessionID, Ref{Owner: repoOwner, Repo: repoName, Number: n, Kind: "issue"}, "branch"); err != nil {
			return err
		}
	}
	return nil
}

// addLink records a link. An explicit link (daftpunk or operator) replaces an inferred one; an
// inferred link never replaces an explicit one.
func addLink(ctx context.Context, q execer, sessionID string, r Ref, source string) error {
	inferred := source != "daftpunk" && source != "operator"
	_, err := q.Exec(ctx, `INSERT INTO session_links (session_id, repo_owner, repo_name, number, kind, source, inferred)
		VALUES ($1, lower($2), lower($3), $4, $5, $6, $7)
		ON CONFLICT (session_id, repo_owner, repo_name, number) DO UPDATE SET
			source = CASE WHEN session_links.inferred AND NOT EXCLUDED.inferred THEN EXCLUDED.source ELSE session_links.source END,
			inferred = session_links.inferred AND EXCLUDED.inferred,
			kind = CASE WHEN session_links.kind = 'reference' THEN EXCLUDED.kind ELSE session_links.kind END`,
		sessionID, r.Owner, r.Repo, r.Number, r.Kind, source, inferred)
	return err
}

type execer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func itoa(n int) string     { return strconv.Itoa(n) }
func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

// repoOf reads the GitHub repository of a working folder from its origin remote. Results,
// including failures such as a deleted worktree, are cached for the life of the process.
func (c *Collector) repoOf(ctx context.Context, cwd string) (string, string) {
	if cwd == "" {
		return "", ""
	}
	if c.repos == nil {
		c.repos = map[string][2]string{}
	}
	if r, ok := c.repos[cwd]; ok {
		return r[0], r[1]
	}
	var owner, repo string
	if st, err := os.Stat(cwd); err == nil && st.IsDir() {
		bin := c.GitBin
		if bin == "" {
			bin = "git"
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		out, err := exec.CommandContext(ctx, bin, "-C", cwd, "remote", "get-url", "origin").Output()
		cancel()
		if err == nil {
			owner, repo = ParseRemote(strings.TrimSpace(string(out)))
		}
	}
	c.repos[cwd] = [2]string{owner, repo}
	return owner, repo
}

// ParseRemote returns the owner and repository of a GitHub remote address, SSH or HTTPS.
func ParseRemote(remote string) (string, string) {
	r := strings.TrimSpace(remote)
	r = strings.TrimSuffix(r, "/")
	r = strings.TrimSuffix(r, ".git")
	for _, p := range []string{"git@github.com:", "ssh://git@github.com/", "https://github.com/", "http://github.com/"} {
		if strings.HasPrefix(r, p) {
			parts := strings.Split(strings.TrimPrefix(r, p), "/")
			if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
				return strings.ToLower(parts[0]), strings.ToLower(parts[1])
			}
		}
	}
	return "", ""
}

// linkRuns marks sessions started by daftpunk runs as dispatched, ties them to their run, and
// links each run's pull request as an explicit (not inferred) daftpunk link.
func (c *Collector) linkRuns(ctx context.Context) error {
	rows, err := c.Pool.Query(ctx, `SELECT s.id, r.id::text, r.subject FROM sessions s
		JOIN runs r ON r.claude_session_id = s.id WHERE s.run_id IS NULL`)
	if err != nil {
		return err
	}
	type pair struct{ session, run, subject string }
	var list []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.session, &p.run, &p.subject); err != nil {
			rows.Close()
			return err
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range list {
		if _, err := c.Pool.Exec(ctx, `UPDATE sessions SET run_id = $2::uuid,
			origin = CASE WHEN origin IN ('interactive', 'automation') THEN 'dispatched' ELSE origin END,
			updated_at = now() WHERE id = $1`, p.session, p.run); err != nil {
			return err
		}
		if ref, err := ghcli.ParsePRRef(p.subject); err == nil {
			if err := addLink(ctx, c.Pool, p.session, Ref{Owner: ref.Owner, Repo: ref.Repo, Number: ref.Number, Kind: "pull_request"}, "daftpunk"); err != nil {
				return err
			}
		}
	}
	return nil
}
