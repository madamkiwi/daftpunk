package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ErrNotFound = errors.New("workflow not found")
	ErrBuiltin  = errors.New("a built-in workflow cannot be changed; copy it instead")
	ErrConflict = errors.New("a workflow with that name already exists")
)

// InvalidError lists every problem with a workflow definition.
type InvalidError struct{ Problems []string }

func (e *InvalidError) Error() string { return "invalid workflow: " + strings.Join(e.Problems, "; ") }

type Workflow struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Builtin     bool   `json:"builtin"`
	Archived    bool   `json:"archived"`
	// Queue names a queue: tickets whose workflows name the same queue run one at a time.
	Queue     string  `json:"queue"`
	Version   int     `json:"version"`
	VersionID string  `json:"versionId"`
	Phases    []Phase `json:"phases"`
	// TicketsPinned counts open tickets whose workflow is attached or in progress.
	TicketsPinned int       `json:"ticketsPinned"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type Store struct {
	Pool *pgxpool.Pool
	// RetryCodes returns a command's retryExitCodes from the operator's settings, or nil when the
	// command is not set up (then that check is skipped).
	RetryCodes func(command string) []int
}

// checkRetryCodes reports a skipTo code that the command also retries on.
func (s *Store) checkRetryCodes(phases []Phase) []string {
	if s.RetryCodes == nil {
		return nil
	}
	var problems []string
	for _, p := range phases {
		if p.SkipTo == nil || p.Action != "run_command" {
			continue
		}
		for _, r := range s.RetryCodes(p.Command) {
			for _, c := range p.SkipTo.ExitCodes {
				if c == r {
					problems = append(problems, fmt.Sprintf("phase %q: exit code %d is in both skipTo and the retryExitCodes of command %q", p.Key, c, p.Command))
				}
			}
		}
	}
	return problems
}

// Seed adds each built-in template, or a new version of it when its phases changed.
func (s *Store) Seed(ctx context.Context) error {
	for _, t := range Templates {
		if p := Validate(t.Phases); len(p) > 0 {
			return &InvalidError{Problems: p}
		}
		phases, _ := json.Marshal(t.Phases)
		tx, err := s.Pool.Begin(ctx)
		if err != nil {
			return err
		}
		var id string
		err = tx.QueryRow(ctx, `INSERT INTO workflows (name, description, builtin) VALUES ($1, $2, true)
			ON CONFLICT (name) DO UPDATE SET description = EXCLUDED.description, builtin = true
			RETURNING id::text`, t.Name, t.Description).Scan(&id)
		if err == nil {
			var latest []byte
			var version int
			err = tx.QueryRow(ctx, `SELECT phases, version FROM workflow_versions WHERE workflow_id::text = $1
				ORDER BY version DESC LIMIT 1`, id).Scan(&latest, &version)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				_, err = tx.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, phases) VALUES ($1::uuid, 1, $2)`, id, phases)
			case err == nil && !sameJSON(latest, phases):
				_, err = tx.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, phases) VALUES ($1::uuid, $2, $3)`,
					id, version+1, phases)
			}
		}
		if err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}

func sameJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}

const workflowSelect = `SELECT w.id::text, w.name, w.description, w.builtin, w.archived, w.queue, v.version, v.id::text, v.phases,
	(SELECT count(*) FROM tickets t JOIN workflow_versions tv ON tv.id = t.workflow_version_id
		WHERE tv.workflow_id = w.id AND t.workflow_status IN ('attached', 'in_progress')), w.updated_at
	FROM workflows w JOIN LATERAL (SELECT * FROM workflow_versions v WHERE v.workflow_id = w.id
		ORDER BY v.version DESC LIMIT 1) v ON true`

func scanWorkflow(row pgx.Row) (Workflow, error) {
	var w Workflow
	var phases []byte
	err := row.Scan(&w.ID, &w.Name, &w.Description, &w.Builtin, &w.Archived, &w.Queue, &w.Version, &w.VersionID, &phases,
		&w.TicketsPinned, &w.UpdatedAt)
	if err == nil {
		err = json.Unmarshal(phases, &w.Phases)
	}
	return w, err
}

// List returns workflows with their latest version: templates first, then by name.
func (s *Store) List(ctx context.Context, archived bool) ([]Workflow, error) {
	rows, err := s.Pool.Query(ctx, workflowSelect+` WHERE $1 OR NOT w.archived ORDER BY w.builtin DESC, w.name`, archived)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Workflow{}
	for rows.Next() {
		w, err := scanWorkflow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) Get(ctx context.Context, id string) (Workflow, error) {
	w, err := scanWorkflow(s.Pool.QueryRow(ctx, workflowSelect+` WHERE w.id::text = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return w, ErrNotFound
	}
	return w, err
}

// Input creates a workflow or changes one. On a change, only the fields sent apply (design rule
// R2), and new phases add a version.
type Input struct {
	Name        *string
	Description *string
	Phases      *[]Phase
	Archived    *bool
	Queue       *string
}

const maxQueue = 100

// cleanQueue trims a queue name and reports a problem when it is too long.
func cleanQueue(q *string) (string, []string) {
	if q == nil {
		return "", nil
	}
	c := strings.TrimSpace(*q)
	if len([]rune(c)) > maxQueue {
		return c, []string{"a queue name can have at most 100 characters"}
	}
	return c, nil
}

func (s *Store) Create(ctx context.Context, in Input) (Workflow, error) {
	var problems []string
	if in.Name == nil || strings.TrimSpace(*in.Name) == "" {
		problems = append(problems, "a workflow needs a name")
	}
	if in.Phases == nil {
		problems = append(problems, "a workflow needs at least one phase")
	} else {
		problems = append(problems, Validate(*in.Phases)...)
		problems = append(problems, s.checkRetryCodes(*in.Phases)...)
	}
	queue, qp := cleanQueue(in.Queue)
	problems = append(problems, qp...)
	if len(problems) > 0 {
		return Workflow{}, &InvalidError{Problems: problems}
	}
	desc := ""
	if in.Description != nil {
		desc = *in.Description
	}
	phases, _ := json.Marshal(*in.Phases)
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return Workflow{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var id string
	err = tx.QueryRow(ctx, `INSERT INTO workflows (name, description, queue) VALUES ($1, $2, $3) RETURNING id::text`,
		strings.TrimSpace(*in.Name), desc, queue).Scan(&id)
	if isUnique(err) {
		return Workflow{}, ErrConflict
	}
	if err != nil {
		return Workflow{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, phases) VALUES ($1::uuid, 1, $2)`, id, phases); err != nil {
		return Workflow{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Workflow{}, err
	}
	return s.Get(ctx, id)
}

func (s *Store) Update(ctx context.Context, id string, in Input) (Workflow, error) {
	cur, err := s.Get(ctx, id)
	if err != nil {
		return cur, err
	}
	if cur.Builtin {
		return cur, ErrBuiltin
	}
	if in.Phases != nil {
		if p := append(Validate(*in.Phases), s.checkRetryCodes(*in.Phases)...); len(p) > 0 {
			return cur, &InvalidError{Problems: p}
		}
	}
	if in.Name != nil && strings.TrimSpace(*in.Name) == "" {
		return cur, &InvalidError{Problems: []string{"a workflow needs a name"}}
	}
	queue, qp := cleanQueue(in.Queue)
	if len(qp) > 0 {
		return cur, &InvalidError{Problems: qp}
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return cur, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if in.Name != nil {
		if _, err := tx.Exec(ctx, `UPDATE workflows SET name = $2, updated_at = now() WHERE id::text = $1`, id,
			strings.TrimSpace(*in.Name)); isUnique(err) {
			return cur, ErrConflict
		} else if err != nil {
			return cur, err
		}
	}
	if in.Description != nil {
		if _, err := tx.Exec(ctx, `UPDATE workflows SET description = $2, updated_at = now() WHERE id::text = $1`, id, *in.Description); err != nil {
			return cur, err
		}
	}
	if in.Archived != nil {
		if _, err := tx.Exec(ctx, `UPDATE workflows SET archived = $2, updated_at = now() WHERE id::text = $1`, id, *in.Archived); err != nil {
			return cur, err
		}
	}
	if in.Queue != nil {
		if _, err := tx.Exec(ctx, `UPDATE workflows SET queue = $2, updated_at = now() WHERE id::text = $1`, id, queue); err != nil {
			return cur, err
		}
	}
	if in.Phases != nil {
		phases, _ := json.Marshal(*in.Phases)
		old, _ := json.Marshal(cur.Phases)
		if !sameJSON(old, phases) {
			if _, err := tx.Exec(ctx, `INSERT INTO workflow_versions (workflow_id, version, phases) VALUES ($1::uuid, $2, $3)`,
				id, cur.Version+1, phases); err != nil {
				return cur, err
			}
			if _, err := tx.Exec(ctx, `UPDATE workflows SET updated_at = now() WHERE id::text = $1`, id); err != nil {
				return cur, err
			}
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return cur, err
	}
	return s.Get(ctx, id)
}

func isUnique(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}
