// Package overview builds the global tray shown on every page: capacity, plan usage, what is in
// flight, what is waiting, and what needs the operator's attention.
//
// "In flight" means a live process or a running review. A queued review is waiting, not active,
// and a recently modified session file is never treated as evidence of active work. Tickets,
// workflow phases, and approval gates arrive with the dispatcher (stage 8); their lists are empty
// until then.
package overview

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/progress"
	"github.com/madamkiwi/daftpunk/internal/settings"
)

type Deps struct {
	Pool     *pgxpool.Pool
	Tracker  *progress.Tracker
	Limiter  *harness.Limiter
	Gate     *harness.Gate
	Settings *settings.Store
}

type Overview struct {
	Capacity       Capacity          `json:"capacity"`
	Usage          harness.GateState `json:"usage"`
	InFlight       InFlight          `json:"inFlight"`
	Waiting        Waiting           `json:"waiting"`
	NeedsAttention NeedsAttention    `json:"needsAttention"`
}

type Capacity struct {
	HarnessInUse      int  `json:"harnessInUse"`
	HarnessMax        int  `json:"harnessMax"`
	ReviewsRunning    int  `json:"reviewsRunning"`
	ReviewConcurrency int  `json:"reviewConcurrency"`
	ReviewsPaused     bool `json:"reviewsPaused"`
}

type InFlight struct {
	Runs    []Run    `json:"runs"`
	Reviews []Review `json:"reviews"`
	Tickets []Item   `json:"tickets"`
	Phases  []Item   `json:"phases"`
}

type Waiting struct {
	Reviews []Review `json:"reviews"`
}

type NeedsAttention struct {
	Reviews  []Review   `json:"reviews"`
	Feedback []Feedback `json:"feedback"`
	Tickets  []Item     `json:"tickets"`
	Phases   []Item     `json:"phases"`
	Gates    []Item     `json:"gates"`
}

// Item is a placeholder shape for lists that later stages fill.
type Item struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

type Run struct {
	ID           string     `json:"id"`
	Kind         string     `json:"kind"`
	Subject      string     `json:"subject"`
	Status       string     `json:"status"`
	StartedAt    *time.Time `json:"startedAt"`
	Attached     bool       `json:"attached"`
	Quiet        bool       `json:"quiet"`
	LastOutputAt *time.Time `json:"lastOutputAt"`
	ToolCalls    int        `json:"toolCalls"`
	Messages     int        `json:"messages"`
}

type Review struct {
	ID        string    `json:"id"`
	RepoOwner string    `json:"repoOwner"`
	RepoName  string    `json:"repoName"`
	PRNumber  int       `json:"prNumber"`
	PRURL     string    `json:"prUrl"`
	PRTitle   string    `json:"prTitle"`
	Status    string    `json:"status"`
	DryRun    bool      `json:"dryRun"`
	Error     string    `json:"error"`
	CreatedAt time.Time `json:"createdAt"`
}

type Feedback struct {
	ID        string     `json:"id"`
	RepoOwner string     `json:"repoOwner"`
	RepoName  string     `json:"repoName"`
	PRNumber  int        `json:"prNumber"`
	PRURL     string     `json:"prUrl"`
	PRTitle   string     `json:"prTitle"`
	Author    string     `json:"author"`
	State     string     `json:"state"`
	URL       string     `json:"url"`
	Submitted *time.Time `json:"submittedAt"`
}

func Build(ctx context.Context, d Deps) (Overview, error) {
	cur := d.Settings.Get()
	o := Overview{
		InFlight:       InFlight{Runs: []Run{}, Reviews: []Review{}, Tickets: []Item{}, Phases: []Item{}},
		Waiting:        Waiting{Reviews: []Review{}},
		NeedsAttention: NeedsAttention{Reviews: []Review{}, Feedback: []Feedback{}, Tickets: []Item{}, Phases: []Item{}, Gates: []Item{}},
	}
	o.Capacity.HarnessInUse, o.Capacity.HarnessMax = d.Limiter.Stats()
	o.Capacity.ReviewConcurrency = cur.Review.Concurrency
	o.Capacity.ReviewsPaused = cur.Review.Paused
	o.Usage = d.Gate.State()
	if o.Usage.Windows == nil {
		o.Usage.Windows = []harness.Window{} // no usage reading yet; an empty list, never null
	}

	// Live runs: the durable row joined with the in-memory progress record.
	rows, err := d.Pool.Query(ctx, `SELECT id::text, kind, subject, status, started_at FROM runs
		WHERE status IN ('running', 'waiting_plan_limit') ORDER BY created_at`)
	if err != nil {
		return o, err
	}
	for rows.Next() {
		var r Run
		if err := rows.Scan(&r.ID, &r.Kind, &r.Subject, &r.Status, &r.StartedAt); err != nil {
			rows.Close()
			return o, err
		}
		if snap, ok := d.Tracker.Get(r.ID); ok {
			r.Attached, r.Quiet, r.LastOutputAt = snap.Attached, snap.Quiet, snap.LastOutputAt
			r.ToolCalls, r.Messages = snap.Work.ToolCalls, snap.Work.Messages
		}
		o.InFlight.Runs = append(o.InFlight.Runs, r)
	}
	rows.Close()

	// Reviews: running ones are in flight, queued ones are waiting, and a pull request whose
	// latest review failed or needs a decision needs attention.
	rows, err = d.Pool.Query(ctx, `SELECT id::text, repo_owner, repo_name, pr_number, pr_url, pr_title, status, dry_run,
		error, created_at FROM (
			SELECT DISTINCT ON (repo_owner, repo_name, pr_number) * FROM reviews
			ORDER BY repo_owner, repo_name, pr_number, created_at DESC) latest
		WHERE status IN ('running', 'queued', 'waiting_draft', 'failed', 'needs_attention')
		ORDER BY created_at`)
	if err != nil {
		return o, err
	}
	for rows.Next() {
		var r Review
		if err := rows.Scan(&r.ID, &r.RepoOwner, &r.RepoName, &r.PRNumber, &r.PRURL, &r.PRTitle, &r.Status, &r.DryRun,
			&r.Error, &r.CreatedAt); err != nil {
			rows.Close()
			return o, err
		}
		switch r.Status {
		case "running":
			o.InFlight.Reviews = append(o.InFlight.Reviews, r)
			o.Capacity.ReviewsRunning++
		case "queued", "waiting_draft":
			o.Waiting.Reviews = append(o.Waiting.Reviews, r)
		default:
			o.NeedsAttention.Reviews = append(o.NeedsAttention.Reviews, r)
		}
	}
	rows.Close()

	rows, err = d.Pool.Query(ctx, `SELECT id::text, repo_owner, repo_name, pr_number, pr_url, pr_title, author, state, url,
		submitted_at FROM pr_feedback WHERE status = 'new' ORDER BY COALESCE(submitted_at, created_at) DESC LIMIT 50`)
	if err != nil {
		return o, err
	}
	for rows.Next() {
		var f Feedback
		if err := rows.Scan(&f.ID, &f.RepoOwner, &f.RepoName, &f.PRNumber, &f.PRURL, &f.PRTitle, &f.Author, &f.State,
			&f.URL, &f.Submitted); err != nil {
			rows.Close()
			return o, err
		}
		o.NeedsAttention.Feedback = append(o.NeedsAttention.Feedback, f)
	}
	rows.Close()
	return o, rows.Err()
}
