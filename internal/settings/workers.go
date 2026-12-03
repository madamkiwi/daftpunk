package settings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/internal/roles"
)

// Worker is a harness profile the operator configures. Roles choose what a run is told to do;
// the worker chooses the model, effort, spend limit, tools, and standing instructions.
type Worker struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Model         string    `json:"model"`
	Effort        string    `json:"effort"`
	FallbackModel string    `json:"fallbackModel"`
	MaxBudgetUSD  *float64  `json:"maxBudgetUsd"`
	Tools         []string  `json:"tools"` // nil means the harness default set
	Instructions  string    `json:"instructions"`
	Enabled       bool      `json:"enabled"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

var (
	ErrWorkerMissing    = errors.New("selected worker does not exist")
	ErrWorkerDisabled   = errors.New("selected worker is disabled")
	ErrWorkerUnassigned = errors.New("no worker is assigned to this role")
	ErrWorkerInUse      = errors.New("worker is selected in settings")
	ErrWorkerConflict   = errors.New("a worker with that name already exists")
	ErrNotFound         = errors.New("not found")
)

var validEfforts = map[string]bool{"": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true}

func (w Worker) validate() error {
	var problems []string
	if strings.TrimSpace(w.Name) == "" {
		problems = append(problems, "name is required")
	}
	if strings.TrimSpace(w.Model) == "" {
		problems = append(problems, "model is required")
	}
	if !validEfforts[w.Effort] {
		problems = append(problems, "effort must be one of low, medium, high, xhigh, max, or empty")
	}
	if w.MaxBudgetUSD != nil && *w.MaxBudgetUSD <= 0 {
		problems = append(problems, "maxBudgetUsd must be positive when set")
	}
	if len(problems) > 0 {
		return &ValidationError{Problems: problems}
	}
	return nil
}

type Workers struct{ pool *pgxpool.Pool }

func NewWorkers(pool *pgxpool.Pool) *Workers { return &Workers{pool: pool} }

const workerCols = `id::text, name, model, effort, fallback_model, max_budget_usd::float8, tools, instructions, enabled, created_at, updated_at`

func scanWorker(row pgx.Row) (Worker, error) {
	var w Worker
	err := row.Scan(&w.ID, &w.Name, &w.Model, &w.Effort, &w.FallbackModel, &w.MaxBudgetUSD, &w.Tools,
		&w.Instructions, &w.Enabled, &w.CreatedAt, &w.UpdatedAt)
	return w, err
}

func (s *Workers) List(ctx context.Context) ([]Worker, error) {
	rows, err := s.pool.Query(ctx, "SELECT "+workerCols+" FROM workers ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Worker{}
	for rows.Next() {
		w, err := scanWorker(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Workers) Get(ctx context.Context, id string) (Worker, error) {
	w, err := scanWorker(s.pool.QueryRow(ctx, "SELECT "+workerCols+" FROM workers WHERE id::text = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Worker{}, ErrNotFound
	}
	return w, err
}

func (s *Workers) GetByName(ctx context.Context, name string) (Worker, error) {
	w, err := scanWorker(s.pool.QueryRow(ctx, "SELECT "+workerCols+" FROM workers WHERE name = $1", name))
	if errors.Is(err, pgx.ErrNoRows) {
		return Worker{}, ErrNotFound
	}
	return w, err
}

func (s *Workers) Create(ctx context.Context, w Worker) (Worker, error) {
	if err := w.validate(); err != nil {
		return Worker{}, err
	}
	out, err := scanWorker(s.pool.QueryRow(ctx, `INSERT INTO workers
		(name, model, effort, fallback_model, max_budget_usd, tools, instructions, enabled)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING `+workerCols,
		w.Name, w.Model, w.Effort, w.FallbackModel, w.MaxBudgetUSD, w.Tools, w.Instructions, w.Enabled))
	return out, uniqueErr(err)
}

func (s *Workers) Update(ctx context.Context, id string, w Worker) (Worker, error) {
	if err := w.validate(); err != nil {
		return Worker{}, err
	}
	out, err := scanWorker(s.pool.QueryRow(ctx, `UPDATE workers SET
		name = $2, model = $3, effort = $4, fallback_model = $5, max_budget_usd = $6, tools = $7,
		instructions = $8, enabled = $9, updated_at = now()
		WHERE id::text = $1 RETURNING `+workerCols,
		id, w.Name, w.Model, w.Effort, w.FallbackModel, w.MaxBudgetUSD, w.Tools, w.Instructions, w.Enabled))
	if errors.Is(err, pgx.ErrNoRows) {
		return Worker{}, ErrNotFound
	}
	return out, uniqueErr(err)
}

// Delete refuses to remove a worker that settings still select, so a selection can never
// silently point at nothing.
func (s *Workers) Delete(ctx context.Context, id string, current Settings) error {
	if current.Review.WorkerID == id || current.Feedback.WorkerID == id {
		return ErrWorkerInUse
	}
	for _, wid := range current.TaskAssignments {
		if wid == id {
			return ErrWorkerInUse
		}
	}
	tag, err := s.pool.Exec(ctx, "DELETE FROM workers WHERE id::text = $1", id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func uniqueErr(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrWorkerConflict
	}
	return err
}

// Resolve picks the worker for a run. An explicit selection must exist and be enabled; it never
// falls back to another worker. With no explicit selection, the role's task assignment is used,
// under the same rule.
func (s *Workers) Resolve(ctx context.Context, cur Settings, role, explicitID string) (Worker, error) {
	id := explicitID
	source := "selected"
	if id == "" {
		id = cur.TaskAssignments[role]
		source = "assigned to " + role
		if id == "" {
			return Worker{}, fmt.Errorf("%w: %s", ErrWorkerUnassigned, role)
		}
	}
	w, err := s.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Worker{}, fmt.Errorf("%w (%s, id %s)", ErrWorkerMissing, source, id)
	}
	if err != nil {
		return Worker{}, err
	}
	if !w.Enabled {
		return Worker{}, fmt.Errorf("%w (%s, %s)", ErrWorkerDisabled, source, w.Name)
	}
	return w, nil
}

// SeedLibrary creates the starting worker library once per install and returns the task
// assignments that point each role at a seeded worker. Later startups return the same mapping
// built from the workers that still carry the seeded names.
func (s *Workers) SeedLibrary(ctx context.Context, deepModel string) (map[string]string, error) {
	type seed struct {
		name, model, effort, instructions string
		roles                             []string
	}
	seeds := []seed{
		{"deep", deepModel, "high", "Think carefully before acting. Prefer small, reversible steps.",
			[]string{roles.Planner, roles.PlannerTurn, roles.TaskPlanner, roles.TaskDecomposer, roles.ConflictResolver}},
		{"builder", "claude-sonnet-5-5", "medium", "Keep changes small and focused on the ticket.",
			[]string{roles.DispatchGeneric, roles.TaskExecutor, roles.TaskInvestigator, roles.TaskDeployer,
				roles.TaskOperator, roles.CodeReviewer, roles.FeedbackAddresser}},
		{"light", "claude-haiku-5-5", "low", "Be brief.",
			[]string{roles.TaskValidator, roles.TicketReviewer, roles.ReviewConversation}},
	}

	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "INSERT INTO install_state (key) VALUES ('workers_seeded') ON CONFLICT DO NOTHING")
		if err != nil || tag.RowsAffected() == 0 {
			return err // already seeded once; never re-create workers the operator removed
		}
		for _, sd := range seeds {
			if _, err := tx.Exec(ctx, `INSERT INTO workers (name, model, effort, instructions, enabled)
				VALUES ($1, $2, $3, $4, true) ON CONFLICT (name) DO NOTHING`,
				sd.name, sd.model, sd.effort, sd.instructions); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("seed workers: %w", err)
	}

	assignments := map[string]string{}
	for _, sd := range seeds {
		w, err := s.GetByName(ctx, sd.name)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, r := range sd.roles {
			assignments[r] = w.ID
		}
	}
	return assignments, nil
}
