package review

// Review intake: three read-only watchers that run together every review.intake.pollSeconds.
//
//   - The request poller finds open pull requests that request the operator's review, directly
//     or through one of the operator's teams, and queues a review for each new request. Requests
//     are de-duplicated by GitHub timeline event: an explicit re-request is a new event and queues
//     a new review; the same event never queues twice.
//   - The re-review watcher queues a reviewed pull request again when its head has moved and then
//     stayed unchanged for the quiet period, or when someone dismisses the review daftpunk posted.
//   - The feedback watcher records reviews other people leave on the operator's own open pull
//     requests, for the "needs attention" list. It writes nothing anywhere but daftpunk's tables.
//
// Each watcher has its own switch in settings, all off by default. None of them posts anything:
// a queued review follows the normal dry-run and publish rules.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/settings"
)

// Review sources set by intake.
const (
	SourceReviewRequested = "review_requested"
	SourceNewCommits      = "new_commits"
	SourceDismissed       = "review_dismissed"
)

// feedbackBaseline is how far back the feedback watcher's first look at a pull request counts
// reviews as new. Older ones are recorded as already acknowledged.
const feedbackBaseline = 7 * 24 * time.Hour

// IntakeResult reports one run of the watchers. A watcher that is switched off is nil.
type IntakeResult struct {
	RanAt     time.Time  `json:"ranAt"`
	Requests  *JobResult `json:"requests"`
	ReReviews *JobResult `json:"reReviews"`
	Feedback  *JobResult `json:"feedback"`
}

// JobResult counts what one watcher did. Queued holds the IDs of reviews it created.
type JobResult struct {
	Checked int      `json:"checked"`
	Queued  []string `json:"queued"`
	Found   int      `json:"found"`
	Errors  []string `json:"errors"`
}

func newJob() *JobResult { return &JobResult{Queued: []string{}, Errors: []string{}} }

func (j *JobResult) fail(format string, args ...any) {
	if len(j.Errors) < 20 {
		j.Errors = append(j.Errors, fmt.Sprintf(format, args...))
	}
}

// startIntake runs the watchers on their schedule until ctx ends. The interval is read again
// after every run, so a settings change applies without a restart.
func (s *Service) startIntake(ctx context.Context) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			cur := s.Settings.Get()
			wait := time.Duration(cur.Review.Intake.PollSeconds) * time.Second
			if wait < 30*time.Second {
				wait = 30 * time.Second
			}
			if s.IntakeInterval > 0 {
				wait = s.IntakeInterval
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			if anyIntakeOn(s.Settings.Get()) {
				s.RunIntake(ctx)
			}
		}
	}()
}

func anyIntakeOn(cur settings.Settings) bool {
	return cur.Review.Intake.Enabled || cur.Review.ReReview.Enabled || cur.Feedback.Watch
}

// RunIntake runs every switched-on watcher once and returns what they did. Runs never overlap:
// a call made while another run is in progress waits for it.
func (s *Service) RunIntake(ctx context.Context) IntakeResult {
	s.intakeMu.Lock()
	defer s.intakeMu.Unlock()
	cur := s.Settings.Get()
	res := IntakeResult{RanAt: time.Now().UTC()}
	if anyIntakeOn(cur) {
		login, err := s.operatorLogin(ctx)
		if err != nil {
			job := newJob()
			job.fail("read the operator's GitHub login: %v", err)
			res.Requests = job
		} else {
			if cur.Review.Intake.Enabled {
				res.Requests = s.pollRequests(ctx, cur, login)
			}
			if cur.Review.ReReview.Enabled {
				res.ReReviews = s.watchReReviews(ctx, cur)
			}
			if cur.Feedback.Watch {
				res.Feedback = s.watchFeedback(ctx, login)
			}
		}
	}
	for _, j := range []*JobResult{res.Requests, res.ReReviews, res.Feedback} {
		if j != nil {
			for _, e := range j.Errors {
				s.Log.Warn("review intake", "error", e)
			}
		}
	}
	s.mu.Lock()
	s.lastIntake = &res
	s.mu.Unlock()
	if res.Requests != nil && len(res.Requests.Queued) > 0 || res.ReReviews != nil && len(res.ReReviews.Queued) > 0 {
		s.poke()
	}
	return res
}

// LastIntake returns the most recent run of the watchers, or nil if none has run.
func (s *Service) LastIntake() *IntakeResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastIntake
}

// --- request poller

func (s *Service) pollRequests(ctx context.Context, cur settings.Settings, login string) *JobResult {
	job := newJob()
	in := cur.Review.Intake
	qualifier := "user-review-requested:" + login
	if in.IncludeTeams {
		qualifier = "review-requested:" + login
	}
	items, err := s.Gh.SearchOpenPRs(ctx, qualifier)
	if err != nil {
		job.fail("search for review requests: %v", err)
		return job
	}
	allowed := map[string]bool{}
	for _, r := range in.Repos {
		allowed[strings.ToLower(r)] = true
	}
	var teams map[string]bool // loaded only when a team request needs checking
	maxAge := time.Duration(in.MaxRequestAgeDays) * 24 * time.Hour
	for _, it := range items {
		ref := it.Ref
		if len(allowed) > 0 && !allowed[strings.ToLower(ref.Owner+"/"+ref.Repo)] {
			continue
		}
		if strings.EqualFold(it.Author, login) {
			continue
		}
		job.Checked++
		if prev, ok, err := s.intakeSeen(ctx, "requests", ref); err != nil {
			job.fail("%s: %v", ref, err)
			continue
		} else if ok && prev == it.UpdatedAt {
			continue // nothing changed since the last look
		}
		events, err := s.Gh.ReviewRequestEvents(ctx, ref)
		if err != nil {
			job.fail("%s: read review requests: %v", ref, err)
			continue
		}
		var latest *ghcli.RequestEvent
		for i := range events {
			ev := events[i]
			mine := strings.EqualFold(ev.User, login)
			if !mine && ev.Team != "" && in.IncludeTeams {
				if teams == nil {
					if teams, err = s.Gh.MyTeams(ctx); err != nil {
						job.fail("read the operator's teams: %v", err)
						teams = map[string]bool{}
					}
				}
				mine = teams[ev.Team]
			}
			if mine && (latest == nil || ev.CreatedAt.After(latest.CreatedAt)) {
				latest = &ev
			}
		}
		if latest != nil && maxAge > 0 && time.Since(latest.CreatedAt) > maxAge {
			latest = nil // too old to pick up; see review.intake.maxRequestAgeDays
		}
		if latest != nil {
			if _, err := s.handleEvent(ctx, job, ref, latest.ID, "review_requested", SourceReviewRequested, in.DryRun); err != nil {
				job.fail("%s: %v", ref, err)
				continue // not marked seen, so the next run tries again
			}
		}
		if err := s.markSeen(ctx, "requests", ref, it.UpdatedAt); err != nil {
			job.fail("%s: %v", ref, err)
		}
	}
	return job
}

// handleEvent queues a review for a timeline event that has not been acted on before, and
// reports whether the event was new. A pull request blocked by a manual stop is recorded without
// queueing anything.
func (s *Service) handleEvent(ctx context.Context, job *JobResult, ref ghcli.PRRef, eventID, kind, source string, dryRun bool) (bool, error) {
	var done bool
	if err := s.Pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM review_intake_events WHERE event_id = $1)",
		eventID).Scan(&done); err != nil {
		return false, err
	}
	if done {
		return false, nil
	}
	job.Found++
	blocked, err := s.blocked(ctx, ref)
	if err != nil {
		return false, err
	}
	var reviewID *string
	outcome := "blocked by a manual stop"
	if !blocked {
		r, created, err := s.store.enqueue(ctx, ref, dryRun, source)
		if err != nil {
			return false, err
		}
		if created {
			reviewID, outcome = &r.ID, "queued"
			job.Queued = append(job.Queued, r.ID)
		} else {
			outcome = "a review of this pull request was already live"
		}
	}
	_, err = s.Pool.Exec(ctx, `INSERT INTO review_intake_events (event_id, kind, repo_owner, repo_name, pr_number, review_id, outcome)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (event_id) DO NOTHING`,
		eventID, kind, ref.Owner, ref.Repo, ref.Number, reviewID, outcome)
	return true, err
}

func (s *Service) blocked(ctx context.Context, ref ghcli.PRRef) (bool, error) {
	var b bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pr_review_blocks
		WHERE repo_owner = $1 AND repo_name = $2 AND pr_number = $3)`, ref.Owner, ref.Repo, ref.Number).Scan(&b)
	return b, err
}

func (s *Service) intakeSeen(ctx context.Context, kind string, ref ghcli.PRRef) (string, bool, error) {
	var updated string
	err := s.Pool.QueryRow(ctx, `SELECT updated_at FROM review_intake_seen
		WHERE kind = $1 AND repo_owner = $2 AND repo_name = $3 AND pr_number = $4`,
		kind, ref.Owner, ref.Repo, ref.Number).Scan(&updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return updated, err == nil, err
}

func (s *Service) markSeen(ctx context.Context, kind string, ref ghcli.PRRef, updated string) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO review_intake_seen (kind, repo_owner, repo_name, pr_number, updated_at)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT (kind, repo_owner, repo_name, pr_number)
		DO UPDATE SET updated_at = EXCLUDED.updated_at, seen_at = now()`, kind, ref.Owner, ref.Repo, ref.Number, updated)
	return err
}

// --- re-review watcher

type watched struct {
	ref           ghcli.PRRef
	headSHA       string
	dryRun        bool
	publishedKind string
	publishedID   *int64
}

func (s *Service) watchReReviews(ctx context.Context, cur settings.Settings) *JobResult {
	job := newJob()
	rr := cur.Review.ReReview
	// The latest review of each pull request, if it succeeded recently and the pull request is
	// not blocked. A live, failed, or stopped latest review is left alone.
	rows, err := s.Pool.Query(ctx, `SELECT repo_owner, repo_name, pr_number, head_sha, dry_run, published_kind, published_id
		FROM (SELECT DISTINCT ON (repo_owner, repo_name, pr_number) * FROM reviews
		      ORDER BY repo_owner, repo_name, pr_number, created_at DESC) latest
		WHERE status = 'succeeded' AND head_sha <> '' AND finished_at > now() - make_interval(days => $1)
		  AND NOT EXISTS (SELECT 1 FROM pr_review_blocks b WHERE b.repo_owner = latest.repo_owner
		                  AND b.repo_name = latest.repo_name AND b.pr_number = latest.pr_number)`, rr.WatchDays)
	if err != nil {
		job.fail("list reviewed pull requests: %v", err)
		return job
	}
	var list []watched
	for rows.Next() {
		var w watched
		if err := rows.Scan(&w.ref.Owner, &w.ref.Repo, &w.ref.Number, &w.headSHA, &w.dryRun, &w.publishedKind, &w.publishedID); err != nil {
			rows.Close()
			job.fail("read reviewed pull requests: %v", err)
			return job
		}
		list = append(list, w)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		job.fail("read reviewed pull requests: %v", err)
		return job
	}

	quiet := time.Duration(rr.QuietMinutes) * time.Minute
	for _, w := range list {
		job.Checked++
		if err := s.checkReReview(ctx, job, w, cur, quiet); err != nil {
			job.fail("%s: %v", w.ref, err)
		}
	}
	return job
}

func (s *Service) checkReReview(ctx context.Context, job *JobResult, w watched, cur settings.Settings, quiet time.Duration) error {
	ws, err := s.Gh.WatchState(ctx, w.ref)
	if err != nil {
		return fmt.Errorf("read pull request state: %w", err)
	}
	if ws.State != "OPEN" {
		return s.forgetWatch(ctx, w.ref)
	}

	// Someone dismissed the review daftpunk posted: review again. A dismissal already acted on
	// falls through to the new-commit check.
	if w.publishedKind == "review" && w.publishedID != nil {
		for _, d := range ws.Dismissals {
			if d.ReviewID == *w.publishedID {
				acted, err := s.handleEvent(ctx, job, w.ref, d.ID, "review_dismissed", SourceDismissed, w.dryRun)
				if err != nil || acted {
					return err
				}
			}
		}
	}

	if ws.HeadRefOid == "" || ws.HeadRefOid == w.headSHA {
		return s.forgetWatch(ctx, w.ref)
	}
	if ws.IsDraft {
		return nil // the review would only wait; look again when it is ready
	}
	if cur.Review.SkipApprovedOnNewCommits && ws.ReviewDecision == "APPROVED" {
		return nil
	}

	// The head moved. Wait until it has stayed the same for the quiet period, so a burst of pushes
	// gets one review.
	var seenHead string
	var seenAt time.Time
	err = s.Pool.QueryRow(ctx, `SELECT head_sha, head_seen_at FROM review_watch
		WHERE repo_owner = $1 AND repo_name = $2 AND pr_number = $3`, w.ref.Owner, w.ref.Repo, w.ref.Number).Scan(&seenHead, &seenAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && seenHead != ws.HeadRefOid) {
		if _, err := s.Pool.Exec(ctx, `INSERT INTO review_watch (repo_owner, repo_name, pr_number, head_sha)
			VALUES ($1, $2, $3, $4) ON CONFLICT (repo_owner, repo_name, pr_number)
			DO UPDATE SET head_sha = EXCLUDED.head_sha, head_seen_at = now()`,
			w.ref.Owner, w.ref.Repo, w.ref.Number, ws.HeadRefOid); err != nil {
			return err
		}
		if quiet > 0 {
			return nil
		}
		seenAt = time.Now()
	} else if err != nil {
		return err
	}
	if time.Since(seenAt) < quiet {
		return nil
	}

	job.Found++
	r, created, err := s.store.enqueue(ctx, w.ref, w.dryRun, SourceNewCommits)
	if err != nil {
		return err
	}
	if created {
		job.Queued = append(job.Queued, r.ID)
	}
	return s.forgetWatch(ctx, w.ref)
}

func (s *Service) forgetWatch(ctx context.Context, ref ghcli.PRRef) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM review_watch WHERE repo_owner = $1 AND repo_name = $2 AND pr_number = $3`,
		ref.Owner, ref.Repo, ref.Number)
	return err
}

// --- feedback watcher

func (s *Service) watchFeedback(ctx context.Context, login string) *JobResult {
	job := newJob()
	items, err := s.Gh.SearchOpenPRs(ctx, "author:"+login)
	if err != nil {
		job.fail("search the operator's pull requests: %v", err)
		return job
	}
	for _, it := range items {
		job.Checked++
		if prev, ok, err := s.intakeSeen(ctx, "feedback", it.Ref); err != nil {
			job.fail("%s: %v", it.Ref, err)
			continue
		} else if ok && prev == it.UpdatedAt {
			continue // a new review changes the pull request's updated time
		}
		if err := s.recordFeedback(ctx, job, it, login); err != nil {
			job.fail("%s: %v", it.Ref, err)
			continue
		}
		if err := s.markSeen(ctx, "feedback", it.Ref, it.UpdatedAt); err != nil {
			job.fail("%s: %v", it.Ref, err)
		}
	}
	return job
}

func (s *Service) recordFeedback(ctx context.Context, job *JobResult, it ghcli.SearchItem, login string) error {
	ref := it.Ref
	reviews, err := s.Gh.PRReviews(ctx, ref)
	if err != nil {
		return fmt.Errorf("read reviews: %w", err)
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO pr_feedback_tracked (repo_owner, repo_name, pr_number) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, ref.Owner, ref.Repo, ref.Number)
		if err != nil {
			return err
		}
		firstLook := tag.RowsAffected() == 1
		for _, rv := range reviews {
			if strings.EqualFold(rv.Author, login) || (rv.State != "CHANGES_REQUESTED" && rv.State != "COMMENTED") {
				continue
			}
			status := "new"
			if firstLook && !rv.SubmittedAt.IsZero() && time.Since(rv.SubmittedAt) > feedbackBaseline {
				status = "acknowledged"
			}
			var submitted *time.Time
			if !rv.SubmittedAt.IsZero() {
				submitted = &rv.SubmittedAt
			}
			tag, err := tx.Exec(ctx, `INSERT INTO pr_feedback (repo_owner, repo_name, pr_number, pr_url, pr_title,
				github_review_id, author, state, body, url, submitted_at, status)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
				ON CONFLICT (repo_owner, repo_name, github_review_id) DO NOTHING`,
				ref.Owner, ref.Repo, ref.Number, it.URL, it.Title, rv.ID, rv.Author, rv.State,
				truncate(rv.Body, 1000), rv.URL, submitted, status)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 1 && status == "new" {
				job.Found++
			}
		}
		return nil
	})
}

func truncate(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

var ErrFeedbackNotFound = errors.New("feedback not found")

// Feedback is one review left on the operator's own pull request.
type Feedback struct {
	ID          string     `json:"id"`
	RepoOwner   string     `json:"repoOwner"`
	RepoName    string     `json:"repoName"`
	PRNumber    int        `json:"prNumber"`
	PRURL       string     `json:"prUrl"`
	PRTitle     string     `json:"prTitle"`
	Author      string     `json:"author"`
	State       string     `json:"state"`
	Body        string     `json:"body"`
	URL         string     `json:"url"`
	SubmittedAt *time.Time `json:"submittedAt"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"createdAt"`
}

// ListFeedback returns feedback with the given status ("" for all), newest first.
func (s *Service) ListFeedback(ctx context.Context, status string, limit int) ([]Feedback, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.Pool.Query(ctx, `SELECT id::text, repo_owner, repo_name, pr_number, pr_url, pr_title, author, state,
		body, url, submitted_at, status, created_at FROM pr_feedback WHERE ($1 = '' OR status = $1)
		ORDER BY COALESCE(submitted_at, created_at) DESC LIMIT $2`, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Feedback{}
	for rows.Next() {
		var f Feedback
		if err := rows.Scan(&f.ID, &f.RepoOwner, &f.RepoName, &f.PRNumber, &f.PRURL, &f.PRTitle, &f.Author, &f.State,
			&f.Body, &f.URL, &f.SubmittedAt, &f.Status, &f.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// AcknowledgeFeedback marks one feedback item as seen, removing it from "needs attention".
func (s *Service) AcknowledgeFeedback(ctx context.Context, id string) (Feedback, error) {
	if _, err := s.Pool.Exec(ctx, `UPDATE pr_feedback SET status = 'acknowledged', acknowledged_at = now()
		WHERE id::text = $1 AND status = 'new'`, id); err != nil {
		return Feedback{}, err
	}
	var f Feedback
	err := s.Pool.QueryRow(ctx, `SELECT id::text, repo_owner, repo_name, pr_number, pr_url, pr_title, author, state,
		body, url, submitted_at, status, created_at FROM pr_feedback WHERE id::text = $1`, id).Scan(
		&f.ID, &f.RepoOwner, &f.RepoName, &f.PRNumber, &f.PRURL, &f.PRTitle, &f.Author, &f.State,
		&f.Body, &f.URL, &f.SubmittedAt, &f.Status, &f.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Feedback{}, ErrFeedbackNotFound
	}
	return f, err
}
