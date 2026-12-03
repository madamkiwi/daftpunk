// Package runs executes harness runs and keeps their durable record.
//
// Execute is the only way services start model work: it writes a run row, waits on the shared
// limiter (concurrency cap plus the plan limit and overage guard), runs the harness with a live
// progress record, saves Claude Code's session id as soon as it appears, and stores the outcome.
package runs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/harness"
	"github.com/madamkiwi/daftpunk/internal/progress"
	"github.com/madamkiwi/daftpunk/internal/settings"
)

type Run struct {
	ID              string             `json:"id"`
	Kind            string             `json:"kind"`
	Subject         string             `json:"subject"`
	Role            string             `json:"role"`
	WorkerID        *string            `json:"workerId"`
	Status          string             `json:"status"`
	ClaudeSessionID string             `json:"claudeSessionId"`
	Model           string             `json:"model"`
	Usage           progress.Usage     `json:"usage"`
	CostUSD         float64            `json:"costUsd"`
	Turns           int                `json:"turns"`
	Error           string             `json:"error"`
	CreatedAt       time.Time          `json:"createdAt"`
	StartedAt       *time.Time         `json:"startedAt"`
	FinishedAt      *time.Time         `json:"finishedAt"`
	Progress        *progress.Snapshot `json:"progress"`
}

type Spec struct {
	Kind    string // which service started it, for example "review" or "dispatch"
	Subject string // what it is about, for example a pull request address
	Role    string
	Worker  settings.Worker
	Request harness.Request
}

type Service struct {
	pool    *pgxpool.Pool
	h       harness.Harness
	limiter *harness.Limiter
	tracker *progress.Tracker
}

func NewService(pool *pgxpool.Pool, h harness.Harness, l *harness.Limiter, t *progress.Tracker) *Service {
	return &Service{pool: pool, h: h, limiter: l, tracker: t}
}

// ApplyWorker fills a request from a worker profile and the operator's harness settings.
// The caller still sets the prompt, working directory, and output schema.
func ApplyWorker(req harness.Request, w settings.Worker, hs settings.HarnessSettings) harness.Request {
	req.Model = w.Model
	req.Effort = w.Effort
	req.FallbackModel = w.FallbackModel
	req.MaxBudgetUSD = w.MaxBudgetUSD
	if w.Tools != nil {
		req.Tools = append([]string{}, w.Tools...)
	}
	req.SettingSources = hs.SettingSources
	req.StrictMCP = hs.StrictMCP
	req.ExcludeDynamic = hs.ExcludeDynamicSections
	req.Bare = hs.Bare
	return req
}

// Execute runs one harness turn to completion and returns the run id and result.
func (s *Service) Execute(ctx context.Context, spec Spec) (string, *harness.Result, error) {
	var workerID *string
	if spec.Worker.ID != "" {
		workerID = &spec.Worker.ID
	}
	var runID string
	if err := s.pool.QueryRow(ctx, `INSERT INTO runs (kind, subject, role, worker_id, status, model)
		VALUES ($1, $2, $3, $4::uuid, 'queued', $5) RETURNING id::text`,
		spec.Kind, spec.Subject, spec.Role, workerID, spec.Request.Model).Scan(&runID); err != nil {
		return "", nil, fmt.Errorf("record run: %w", err)
	}

	bg := context.WithoutCancel(ctx) // durable writes must land even if the run is cancelled
	release, err := s.limiter.Acquire(ctx, func(harness.GateState) {
		_, _ = s.pool.Exec(bg, "UPDATE runs SET status = 'waiting_plan_limit' WHERE id = $1", runID)
	})
	if err != nil {
		s.finish(bg, runID, "cancelled", nil, err)
		return runID, nil, err
	}
	defer release()

	if _, err := s.pool.Exec(ctx, "UPDATE runs SET status = 'running', started_at = now() WHERE id = $1", runID); err != nil {
		return runID, nil, err
	}
	rec := s.tracker.Start(runID, func(sessionID string) {
		_, _ = s.pool.Exec(bg, "UPDATE runs SET claude_session_id = $2 WHERE id = $1", runID, sessionID)
	})
	defer s.tracker.Finish(runID)

	res, runErr := s.h.Run(ctx, spec.Request, rec)
	status := "succeeded"
	switch {
	case runErr != nil && ctx.Err() != nil:
		status = "cancelled"
	case runErr != nil:
		status = "failed"
	}
	s.finish(bg, runID, status, res, runErr)
	return runID, res, runErr
}

func (s *Service) finish(ctx context.Context, runID, status string, res *harness.Result, runErr error) {
	errText := ""
	if runErr != nil {
		errText = runErr.Error()
	}
	usage := []byte("{}")
	var cost float64
	turns := 0
	model := ""
	sessionID := ""
	if res != nil {
		usage, _ = json.Marshal(res.Usage)
		cost = res.Usage.CostUSD
		turns = res.Turns
		model = res.Model
		sessionID = res.SessionID
	}
	_, _ = s.pool.Exec(ctx, `UPDATE runs SET status = $2, usage = $3, cost_usd = $4, turns = $5, error = $6,
		model = COALESCE(NULLIF($7, ''), model), claude_session_id = COALESCE(NULLIF($8, ''), claude_session_id),
		finished_at = now() WHERE id = $1`,
		runID, status, usage, cost, turns, errText, model, sessionID)
}

// Recover marks runs that were live when the server stopped as interrupted. Their processes died
// with the server, so they can never report back.
func (s *Service) Recover(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `UPDATE runs SET status = 'interrupted', finished_at = now(),
		error = CASE WHEN error = '' THEN 'server stopped while the run was live' ELSE error END
		WHERE status IN ('queued', 'waiting_plan_limit', 'running')`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

const runCols = `id::text, kind, subject, role, worker_id::text, status, claude_session_id, model, usage,
	cost_usd::float8, turns, error, created_at, started_at, finished_at`

func (s *Service) scan(row pgx.Row) (Run, error) {
	var r Run
	var usage []byte
	err := row.Scan(&r.ID, &r.Kind, &r.Subject, &r.Role, &r.WorkerID, &r.Status, &r.ClaudeSessionID, &r.Model,
		&usage, &r.CostUSD, &r.Turns, &r.Error, &r.CreatedAt, &r.StartedAt, &r.FinishedAt)
	if err != nil {
		return r, err
	}
	_ = json.Unmarshal(usage, &r.Usage)
	if snap, ok := s.tracker.Get(r.ID); ok {
		r.Progress = &snap
	}
	return r, nil
}

var ErrNotFound = errors.New("run not found")

func (s *Service) Get(ctx context.Context, id string) (Run, error) {
	r, err := s.scan(s.pool.QueryRow(ctx, "SELECT "+runCols+" FROM runs WHERE id::text = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	return r, err
}

func (s *Service) List(ctx context.Context, limit int) ([]Run, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, "SELECT "+runCols+" FROM runs ORDER BY created_at DESC LIMIT $1", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Run{}
	for rows.Next() {
		r, err := s.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
