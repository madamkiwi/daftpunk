// Package review runs code reviews of pull requests. A review is keyed by pull request and
// needs no ticket.
//
// One review: read the pull request (stop if closed, wait if draft), check out its head in a
// detached worktree, fetch the diff and a complete discussion snapshot (failing the attempt if
// that fetch fails), run the selected worker read-only for structured findings, derive the
// verdict from the findings alone, then either withhold everything (dry run or publishing off)
// or check the pull request again and post exactly one review.
//
// The queue is durable and first in, first out, with its own capacity. Failures before
// publication retry after 30 seconds, 2 minutes, and 10 minutes, with deadlines stored in
// Postgres. A submission GitHub rejects, or whose outcome is unknown, is never repeated
// automatically; the review waits for the operator.
package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/ghcli"
	"github.com/madamkiwi/daftpunk/internal/gitx"
	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/prompts"
	"github.com/madamkiwi/daftpunk/internal/roles"
	"github.com/madamkiwi/daftpunk/internal/runs"
	"github.com/madamkiwi/daftpunk/internal/settings"
)

// DefaultRetryDelays are the waits after the first, second, and third failed attempt.
var DefaultRetryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}

// readOnlyTools is the tool set a reviewer gets when its worker does not choose one.
var readOnlyTools = []string{"Read", "Grep", "Glob", "Bash"}

type Deps struct {
	Pool     *pgxpool.Pool
	Gh       *ghcli.Client
	Git      *gitx.Manager
	Runs     *runs.Service
	Workers  *settings.Workers
	Settings *settings.Store
	Prompts  *prompts.Registry
	Gate     *harness.Gate
	DataDir  string
	Log      *slog.Logger
}

type Service struct {
	Deps
	store store

	RetryDelays  []time.Duration
	DraftRecheck time.Duration
	TickInterval time.Duration
	// IntakeInterval, when set, replaces review.intake.pollSeconds. Used by tests.
	IntakeInterval time.Duration

	mu      sync.Mutex
	active  map[string]context.CancelFunc
	login   string
	wake    chan struct{}
	stopAll context.CancelFunc
	wg      sync.WaitGroup

	intakeMu   sync.Mutex // one intake run at a time
	lastIntake *IntakeResult
}

func New(d Deps) *Service {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{
		Deps:         d,
		store:        store{pool: d.Pool},
		RetryDelays:  DefaultRetryDelays,
		DraftRecheck: 5 * time.Minute,
		TickInterval: 2 * time.Second,
		active:       map[string]context.CancelFunc{},
		wake:         make(chan struct{}, 1),
	}
}

// Recover runs at startup, before any review launches. A review that was posting when the
// server stopped has an unknown outcome and waits for the operator; any other running review
// goes back to the queue.
func Recover(ctx context.Context, pool *pgxpool.Pool) (unknown, requeued int64, err error) {
	tag, err := pool.Exec(ctx, `UPDATE reviews SET status = 'needs_attention', publish_state = 'unknown',
		next_attempt_at = NULL, finished_at = now(), updated_at = now(),
		error = 'the server stopped while a submission to GitHub was in flight; check the pull request before running it again'
		WHERE status = 'running' AND publish_state = 'posting'`)
	if err != nil {
		return 0, 0, err
	}
	unknown = tag.RowsAffected()
	tag, err = pool.Exec(ctx, `UPDATE reviews SET status = 'queued', next_attempt_at = now(), updated_at = now(),
		error = 'the server stopped during the review; queued again' WHERE status = 'running'`)
	if err != nil {
		return unknown, 0, err
	}
	return unknown, tag.RowsAffected(), nil
}

// Start runs the launch loop and the intake watchers until Stop is called.
func (s *Service) Start(parent context.Context) {
	ctx, cancel := context.WithCancel(parent)
	s.stopAll = cancel
	s.startIntake(ctx)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(s.TickInterval)
		defer t.Stop()
		for {
			s.launchAvailable(ctx)
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			case <-s.wake:
			}
		}
	}()
}

// Stop cancels the loop and every running review, then waits for them to finish.
func (s *Service) Stop() {
	if s.stopAll != nil {
		s.stopAll()
	}
	s.wg.Wait()
}

func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// canClaim reports whether another review may launch now, and whether only a prioritized one may.
func (s *Service) canClaim() (ok, priorityOnly bool) {
	cur := s.Settings.Get()
	if cur.Review.Paused {
		return false, false
	}
	if s.Gate != nil && !s.Gate.State().Open {
		return false, false // the plan limit or overage guard holds new work; reviews stay queued
	}
	s.mu.Lock()
	n := len(s.active)
	s.mu.Unlock()
	switch {
	case n < cur.Review.Concurrency:
		return true, false
	case n < cur.Review.Concurrency+1:
		return true, true
	}
	return false, false
}

func (s *Service) launchAvailable(ctx context.Context) {
	for {
		ok, prioOnly := s.canClaim()
		if !ok {
			return
		}
		r, err := s.store.claim(ctx, prioOnly)
		if err != nil || r == nil {
			if err != nil && ctx.Err() == nil {
				s.Log.Error("claim review", "error", err)
			}
			return
		}
		rctx := s.register(ctx, r.ID)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.process(rctx, *r)
		}()
	}
}

// ProcessNext claims one due review and runs it to completion on the caller's goroutine. It
// follows the same pause, guard, and capacity rules as the loop. Used by tests.
func (s *Service) ProcessNext(ctx context.Context) (bool, error) {
	ok, prioOnly := s.canClaim()
	if !ok {
		return false, nil
	}
	r, err := s.store.claim(ctx, prioOnly)
	if err != nil || r == nil {
		return false, err
	}
	s.process(s.register(ctx, r.ID), *r)
	return true, nil
}

func (s *Service) register(parent context.Context, id string) context.Context {
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	s.active[id] = cancel
	s.mu.Unlock()
	return ctx
}

func (s *Service) process(ctx context.Context, r Review) {
	defer func() {
		s.mu.Lock()
		if cancel, ok := s.active[r.ID]; ok {
			cancel()
			delete(s.active, r.ID)
		}
		s.mu.Unlock()
		s.poke()
	}()
	if err := s.run(ctx, r); err != nil && ctx.Err() == nil {
		s.Log.Error("review", "id", r.ID, "pr", r.Ref().String(), "error", err)
	}
}

// --- outcomes. Every final update requires status 'running', so a review the operator stopped
// while it ran keeps its stopped status.

func (s *Service) bg() context.Context { return context.Background() }

func (s *Service) finish(r Review, status, msg string) error {
	_, err := s.Pool.Exec(s.bg(), `UPDATE reviews SET status = $2, error = $3, next_attempt_at = NULL,
		finished_at = now(), updated_at = now() WHERE id = $1 AND status = 'running'`, r.ID, status, msg)
	return err
}

// failAttempt records a failure before publication and schedules the next retry, if any.
func (s *Service) failAttempt(r Review, cause error) error {
	attempts := r.Attempts + 1
	if attempts <= len(s.RetryDelays) {
		delay := s.RetryDelays[attempts-1]
		_, err := s.Pool.Exec(s.bg(), `UPDATE reviews SET status = 'queued', attempts = $2, error = $3,
			next_attempt_at = now() + make_interval(secs => $4), updated_at = now() WHERE id = $1 AND status = 'running'`,
			r.ID, attempts, cause.Error(), delay.Seconds())
		if err == nil {
			err = cause
		}
		return err
	}
	_, err := s.Pool.Exec(s.bg(), `UPDATE reviews SET status = 'failed', attempts = $2, error = $3,
		next_attempt_at = NULL, finished_at = now(), updated_at = now() WHERE id = $1 AND status = 'running'`,
		r.ID, attempts, cause.Error())
	if err == nil {
		err = cause
	}
	return err
}

// requeue puts a review back without counting an attempt (draft, or head moved).
func (s *Service) requeue(r Review, status string, after time.Duration, msg string) error {
	_, err := s.Pool.Exec(s.bg(), `UPDATE reviews SET status = $2, error = $3,
		next_attempt_at = now() + make_interval(secs => $4), updated_at = now() WHERE id = $1 AND status = 'running'`,
		r.ID, status, msg, after.Seconds())
	return err
}

func (s *Service) operatorLogin(ctx context.Context) (string, error) {
	s.mu.Lock()
	login := s.login
	s.mu.Unlock()
	if login != "" {
		return login, nil
	}
	login, err := s.Gh.Login(ctx)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.login = login
	s.mu.Unlock()
	return login, nil
}

// agentOutput is the structured answer the reviewer must return.
type agentOutput struct {
	Summary  string `json:"summary"`
	Findings []struct {
		Severity string `json:"severity"`
		Title    string `json:"title"`
		Path     string `json:"path"`
		Line     int    `json:"line"`
		Body     string `json:"body"`
	} `json:"findings"`
}

var findingsSchema = json.RawMessage(`{
  "type": "object",
  "required": ["summary", "findings"],
  "additionalProperties": false,
  "properties": {
    "summary": {"type": "string"},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["severity", "title", "path", "line", "body"],
        "additionalProperties": false,
        "properties": {
          "severity": {"type": "string", "enum": ["P0", "P1", "P2", "P3"]},
          "title": {"type": "string"},
          "path": {"type": "string"},
          "line": {"type": "integer", "minimum": 0},
          "body": {"type": "string"}
        }
      }
    }
  }
}`)

// Verdict is derived from the findings alone: any P0 or P1 requests changes.
func Verdict(fs []Finding) string {
	for _, f := range fs {
		if f.Severity == "P0" || f.Severity == "P1" {
			return "REQUEST_CHANGES"
		}
	}
	return "APPROVE"
}

func (s *Service) run(ctx context.Context, r Review) error {
	ref := r.Ref()

	// 1. Read the pull request.
	pr, err := s.Gh.PRView(ctx, ref)
	if err != nil {
		return s.failAttempt(r, fmt.Errorf("read pull request: %w", err))
	}
	if pr.State != "OPEN" {
		return s.finish(r, "skipped", "the pull request is "+strings.ToLower(pr.State)+"; nothing to review")
	}
	if pr.IsDraft {
		return s.requeue(r, "waiting_draft", s.DraftRecheck, "the pull request is a draft; waiting until it is ready")
	}
	reviewed := pr.HeadRefOid
	if _, err := s.Pool.Exec(ctx, `UPDATE reviews SET pr_title = $2, pr_author = $3, head_sha = $4, error = '',
		updated_at = now() WHERE id = $1`, r.ID, pr.Title, pr.Author.Login, reviewed); err != nil {
		return err
	}

	// 2. Detached worktree of the head commit. Removed afterwards only if owned and clean.
	wt, err := s.Git.AddDetached(ctx, ref.Owner, ref.Repo, ref.Number, reviewed,
		fmt.Sprintf("review-%d", ref.Number), "review "+r.ID)
	if err != nil {
		return s.failAttempt(r, fmt.Errorf("prepare worktree: %w", err))
	}
	defer func() {
		if err := s.Git.Remove(s.bg(), wt); err != nil {
			s.Log.Warn("worktree preserved", "path", wt.Path, "reason", err)
		}
	}()

	// 3. Diff and the complete discussion, outside the checkout.
	dir := filepath.Join(s.DataDir, "reviews", r.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	diff, err := s.Gh.PRDiff(ctx, ref)
	if err != nil {
		return s.failAttempt(r, fmt.Errorf("fetch diff: %w", err))
	}
	idx := ParseDiff(diff)
	disc, err := s.Gh.FetchDiscussion(ctx, ref)
	if err != nil {
		return s.failAttempt(r, fmt.Errorf("fetch discussion (a review never runs without it): %w", err))
	}
	prev, err := s.store.previousFindings(ctx, ref, r.ID)
	if err != nil {
		return err
	}
	if err := writeInputs(dir, diff, idx.Files(), disc, prev); err != nil {
		return err
	}

	// 4. Run the selected worker read-only. An explicit selection never falls back.
	cur := s.Settings.Get()
	worker, err := s.Workers.Resolve(ctx, cur, roles.CodeReviewer, cur.Review.WorkerID)
	if err != nil {
		return s.finish(r, "failed", "no usable reviewer worker: "+err.Error())
	}
	sys, err := s.Prompts.Compose(ctx, roles.CodeReviewer, worker.Instructions)
	if err != nil {
		return err
	}
	req := runs.ApplyWorker(harness.Request{
		Cwd: wt.Path, Prompt: taskPrompt(pr, dir, len(prev) > 0), AppendSystemPrompt: sys,
		ReadOnly: true, JSONSchema: findingsSchema, AddDirs: []string{dir},
	}, worker, cur.Harness)
	if worker.Tools == nil {
		req.Tools = readOnlyTools
	}
	runID, res, runErr := s.Runs.Execute(ctx, runs.Spec{Kind: "review", Subject: ref.URL(),
		Role: roles.CodeReviewer, Worker: worker, Request: req})
	if runID != "" {
		_, _ = s.Pool.Exec(s.bg(), "UPDATE reviews SET run_id = $2, worker_id = $3 WHERE id = $1", r.ID, runID, worker.ID)
	}
	if ctx.Err() != nil {
		return ctx.Err() // stopped by the operator or the server; status was set by whoever stopped it
	}
	if runErr != nil {
		return s.failAttempt(r, fmt.Errorf("reviewer run: %w", runErr))
	}
	var out agentOutput
	if res == nil || len(res.Structured) == 0 || json.Unmarshal(res.Structured, &out) != nil {
		return s.failAttempt(r, errors.New("reviewer returned no structured findings"))
	}
	findings := make([]Finding, 0, len(out.Findings))
	for _, f := range out.Findings {
		switch f.Severity {
		case "P0", "P1", "P2", "P3":
		default:
			return s.failAttempt(r, fmt.Errorf("reviewer returned an unknown severity %q", f.Severity))
		}
		findings = append(findings, Finding{Severity: f.Severity, Title: strings.TrimSpace(f.Title),
			Path: strings.TrimPrefix(f.Path, "./"), Line: f.Line, Body: strings.TrimSpace(f.Body), Disposition: "withheld"})
	}

	// 5. Verdict from the findings alone.
	verdict := Verdict(findings)
	if err := s.store.replaceFindings(s.bg(), r.ID, findings); err != nil {
		return err
	}
	if _, err := s.Pool.Exec(s.bg(), `UPDATE reviews SET summary = $2, recommended_verdict = $3, updated_at = now()
		WHERE id = $1`, r.ID, strings.TrimSpace(out.Summary), verdict); err != nil {
		return err
	}

	// Dry run or publishing off: nothing is posted; findings are stored as withheld.
	cur = s.Settings.Get()
	if r.DryRun || !cur.Review.Publish {
		if _, err := s.Pool.Exec(s.bg(), "UPDATE reviews SET publish_state = 'withheld' WHERE id = $1", r.ID); err != nil {
			return err
		}
		return s.finish(r, "succeeded", "")
	}
	return s.publish(ctx, r, pr, reviewed, strings.TrimSpace(out.Summary), verdict, findings, idx, cur)
}

func (s *Service) publish(ctx context.Context, r Review, pr ghcli.PR, reviewed, summary, verdict string,
	findings []Finding, idx *DiffIndex, cur settings.Settings) error {
	ref := r.Ref()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// 6. Check the pull request again right before posting.
	now, err := s.Gh.PRView(ctx, ref)
	if err != nil {
		return s.failAttempt(r, fmt.Errorf("re-read pull request before posting: %w", err))
	}
	if now.State != "OPEN" {
		return s.finish(r, "skipped", "the pull request was "+strings.ToLower(now.State)+" during the review; nothing posted")
	}
	if now.HeadRefOid != reviewed && !cur.Review.PinReviewedCommit {
		return s.requeue(r, "queued", 0, fmt.Sprintf("the head moved from %.7s to %.7s during the review; reviewing again",
			reviewed, now.HeadRefOid))
	}

	login, err := s.operatorLogin(ctx)
	if err != nil {
		return s.failAttempt(r, fmt.Errorf("read the operator's GitHub login: %w", err))
	}
	own := strings.EqualFold(pr.Author.Login, login)
	posted, err := s.store.postedFingerprints(ctx, ref, r.ID)
	if err != nil {
		return err
	}
	plan := PlanPost(findings, idx, posted, own, cur.Review.PostOnlyBlocking)
	if err := s.store.replaceFindings(s.bg(), r.ID, plan.Findings); err != nil {
		return err
	}

	// Mark the submission in flight before making it. If the server dies now, recovery knows
	// the outcome is unknown instead of posting a second time.
	tag, err := s.Pool.Exec(s.bg(), `UPDATE reviews SET publish_state = 'posting', updated_at = now()
		WHERE id = $1 AND status = 'running'`, r.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil // stopped by the operator just before posting
	}

	// Once started, a submission is never abandoned midway, even if the review is stopped.
	postCtx := context.WithoutCancel(ctx)
	var pub ghcli.Published
	kind := "review"
	if own {
		kind = "comment"
		pub, err = s.Gh.PostComment(postCtx, ref, CommentBody(summary, plan))
		if err == nil {
			pub.State = "COMMENTED"
		}
	} else {
		pub, err = s.Gh.SubmitReview(postCtx, ref, ghcli.ReviewSubmission{
			CommitID: reviewed, Event: verdict, Body: ReviewBodyText(summary, verdict, plan, cur.Review.SilentApprove),
			Comments: plan.Inline,
		})
	}

	switch {
	case err == nil:
		_, _ = s.Pool.Exec(s.bg(), `UPDATE review_findings SET posted = true
			WHERE review_id = $1 AND disposition IN ('inline', 'body')`, r.ID)
		if _, err := s.Pool.Exec(s.bg(), `UPDATE reviews SET publish_state = 'published', published_kind = $2,
			published_id = $3, published_state = $4, published_url = $5, published_commit = $6, updated_at = now()
			WHERE id = $1`, r.ID, kind, pub.ID, pub.State, pub.HTMLURL, reviewed); err != nil {
			return err
		}
		_, err := s.Pool.Exec(s.bg(), `UPDATE reviews SET status = 'succeeded', error = '', next_attempt_at = NULL,
			finished_at = now() WHERE id = $1 AND status IN ('running', 'stopped')`, r.ID)
		return err
	case ghcli.Rejected(err):
		// GitHub refused it, so nothing was written. Sending the same submission again would be
		// refused again, and a retry would first rerun the whole paid review, so stop and let the
		// operator decide (design rule R1). Rerun stays available.
		_, uerr := s.Pool.Exec(s.bg(), `UPDATE reviews SET publish_state = 'rejected', status = 'needs_attention',
			next_attempt_at = NULL, finished_at = now(), updated_at = now(), error = $2
			WHERE id = $1 AND status IN ('running', 'stopped')`, r.ID,
			"GitHub rejected the submission, so nothing was posted. The findings are kept; rerun the review once the cause is fixed: "+err.Error())
		if uerr != nil {
			return uerr
		}
		return err
	default:
		// We cannot tell whether GitHub received it. Never repeat it automatically.
		_, uerr := s.Pool.Exec(s.bg(), `UPDATE reviews SET publish_state = 'unknown', status = 'needs_attention',
			next_attempt_at = NULL, finished_at = now(), updated_at = now(),
			error = $2 WHERE id = $1`, r.ID,
			"the submission to GitHub has an unknown outcome; check the pull request before running it again: "+err.Error())
		if uerr != nil {
			return uerr
		}
		return err
	}
}

// --- operator actions

// Enqueue adds pasted pull request links to the queue. dryRun defaults to true at the API.
func (s *Service) Enqueue(ctx context.Context, links []string, dryRun bool) ([]Review, error) {
	var refs []ghcli.PRRef
	for _, l := range links {
		ref, err := ghcli.ParsePRRef(l)
		if err != nil {
			return nil, &InputError{Msg: err.Error()}
		}
		refs = append(refs, ref)
	}
	out := make([]Review, 0, len(refs))
	for _, ref := range refs {
		r, _, err := s.store.enqueue(ctx, ref, dryRun, "manual")
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	s.poke()
	return out, nil
}

type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

var ErrInvalidState = errors.New("the review is not in a state that allows this")

func (s *Service) Get(ctx context.Context, id string) (Review, error) { return s.store.get(ctx, id) }

func (s *Service) List(ctx context.Context, status string, limit int) ([]Review, error) {
	return s.store.list(ctx, status, limit)
}

// StopReview cancels a review and its pending retries, and blocks future automatic reviews of the
// pull request until the operator resumes it.
func (s *Service) StopReview(ctx context.Context, id string) (Review, error) {
	r, err := s.store.get(ctx, id)
	if err != nil {
		return Review{}, err
	}
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE reviews SET status = 'stopped', next_attempt_at = NULL, finished_at = now(),
			error = 'stopped by the operator', updated_at = now()
			WHERE id = $1 AND status IN ('queued', 'waiting_draft', 'running')`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO pr_review_blocks (repo_owner, repo_name, pr_number, review_id)
			VALUES ($1, $2, $3, $4) ON CONFLICT (repo_owner, repo_name, pr_number) DO UPDATE SET review_id = EXCLUDED.review_id,
			blocked_at = now()`, r.RepoOwner, r.RepoName, r.PRNumber, id)
		return err
	})
	if err != nil {
		return Review{}, err
	}
	s.mu.Lock()
	if cancel, ok := s.active[id]; ok {
		cancel()
	}
	s.mu.Unlock()
	return s.store.get(ctx, id)
}

// Resume lifts the block on the pull request and, if this review was stopped, queues it again.
func (s *Service) Resume(ctx context.Context, id string) (Review, error) {
	r, err := s.store.get(ctx, id)
	if err != nil {
		return Review{}, err
	}
	if _, err := s.Pool.Exec(ctx, `DELETE FROM pr_review_blocks WHERE repo_owner = $1 AND repo_name = $2 AND pr_number = $3`,
		r.RepoOwner, r.RepoName, r.PRNumber); err != nil {
		return Review{}, err
	}
	if r.Status == "stopped" {
		_, err := s.Pool.Exec(ctx, `UPDATE reviews SET status = 'queued', attempts = 0, next_attempt_at = now(),
			finished_at = NULL, error = '', updated_at = now() WHERE id = $1 AND status = 'stopped'`, id)
		if err != nil && !isUniqueViolation(err) { // another live review of this pull request already exists
			return Review{}, err
		}
	}
	s.poke()
	return s.store.get(ctx, id)
}

// Prioritize lets a queued review jump the queue, using at most one slot above capacity.
func (s *Service) Prioritize(ctx context.Context, id string) (Review, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE reviews SET priority = true, updated_at = now()
		WHERE id = $1 AND status IN ('queued', 'waiting_draft')`, id)
	if err != nil {
		return Review{}, err
	}
	if tag.RowsAffected() == 0 {
		if _, err := s.store.get(ctx, id); err != nil {
			return Review{}, err
		}
		return Review{}, ErrInvalidState
	}
	s.poke()
	return s.store.get(ctx, id)
}

// Rerun queues a fresh review of the same pull request. It is the operator's explicit choice,
// so it is allowed after an unknown submission outcome too.
func (s *Service) Rerun(ctx context.Context, id string, dryRun bool) (Review, error) {
	r, err := s.store.get(ctx, id)
	if err != nil {
		return Review{}, err
	}
	nr, _, err := s.store.enqueue(ctx, r.Ref(), dryRun, "rerun")
	if err != nil {
		return Review{}, err
	}
	s.poke()
	return nr, nil
}
