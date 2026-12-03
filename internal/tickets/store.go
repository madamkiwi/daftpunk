package tickets

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store edits the ticket fields daftpunk keeps locally (the contract and the work stream), lists
// a ticket's history, and manages work streams. State never changes here; that goes through
// Transition.
type Store struct {
	Pool *pgxpool.Pool
}

// FieldsPatch changes only the fields it sets (design rule R2). An empty string clears a text
// field; WorkStreamID set to "" removes the ticket from its work stream.
type FieldsPatch struct {
	Objective       *string
	SuccessCriteria *string
	AcceptanceTest  *string
	Context         *string
	Before          *string
	After           *string
	WorkStreamID    *string
}

func (s *Store) UpdateFields(ctx context.Context, id string, p FieldsPatch) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var project string
	err = tx.QueryRow(ctx, `SELECT project_id::text FROM tickets WHERE id::text = $1 FOR UPDATE`, id).Scan(&project)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	set := func(col string, v *string) error {
		if v == nil {
			return nil
		}
		_, err := tx.Exec(ctx, `UPDATE tickets SET `+col+` = $2, updated_at = now() WHERE id::text = $1`, id, *v)
		return err
	}
	for col, v := range map[string]*string{"objective": p.Objective, "success_criteria": p.SuccessCriteria,
		"acceptance_test": p.AcceptanceTest, "context": p.Context, "before_text": p.Before, "after_text": p.After} {
		if err := set(col, v); err != nil {
			return err
		}
	}
	if p.WorkStreamID != nil {
		var ws any
		if *p.WorkStreamID != "" {
			var wsProject string
			err := tx.QueryRow(ctx, `SELECT project_id::text FROM work_streams WHERE id::text = $1`, *p.WorkStreamID).Scan(&wsProject)
			if errors.Is(err, pgx.ErrNoRows) {
				return &Refusal{Msg: "no such work stream"}
			}
			if err != nil {
				return err
			}
			if wsProject != project {
				return &Refusal{Msg: "the work stream belongs to another project"}
			}
			ws = *p.WorkStreamID
		}
		if _, err := tx.Exec(ctx, `UPDATE tickets SET work_stream_id = $2::uuid, updated_at = now() WHERE id::text = $1`, id, ws); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

type Event struct {
	ID        int64          `json:"id"`
	Kind      string         `json:"kind"`
	FromState string         `json:"fromState"`
	ToState   string         `json:"toState"`
	Source    string         `json:"source"`
	Detail    map[string]any `json:"detail"`
	CreatedAt time.Time      `json:"createdAt"`
}

// Events returns a ticket's history, newest first.
func (s *Store) Events(ctx context.Context, id string, limit int) ([]Event, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.Pool.Query(ctx, `SELECT id, kind, from_state, to_state, source, detail, created_at FROM ticket_events
		WHERE ticket_id::text = $1 ORDER BY id DESC LIMIT $2`, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		var detail []byte
		if err := rows.Scan(&e.ID, &e.Kind, &e.FromState, &e.ToState, &e.Source, &detail, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Detail = map[string]any{}
		_ = json.Unmarshal(detail, &e.Detail)
		out = append(out, e)
	}
	return out, rows.Err()
}

type WorkStream struct {
	ID        string    `json:"id"`
	ProjectID string    `json:"projectId"`
	Title     string    `json:"title"`
	Plan      string    `json:"plan"`
	Branch    string    `json:"branch"`
	Tickets   int       `json:"tickets"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// WorkStreamInput creates a work stream or changes only the fields it sets (design rule R2).
type WorkStreamInput struct {
	ProjectID *string
	Title     *string
	Plan      *string
	Branch    *string
}

const wsSelect = `SELECT w.id::text, w.project_id::text, w.title, w.plan, w.branch,
	(SELECT count(*) FROM tickets t WHERE t.work_stream_id = w.id), w.updated_at FROM work_streams w`

func scanWS(row pgx.Row) (WorkStream, error) {
	var w WorkStream
	err := row.Scan(&w.ID, &w.ProjectID, &w.Title, &w.Plan, &w.Branch, &w.Tickets, &w.UpdatedAt)
	return w, err
}

func (s *Store) WorkStreams(ctx context.Context, projectID string) ([]WorkStream, error) {
	rows, err := s.Pool.Query(ctx, wsSelect+` WHERE $1 = '' OR w.project_id::text = $1 ORDER BY w.title`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkStream{}
	for rows.Next() {
		w, err := scanWS(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) WorkStream(ctx context.Context, id string) (WorkStream, error) {
	w, err := scanWS(s.Pool.QueryRow(ctx, wsSelect+` WHERE w.id::text = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return w, ErrWorkStreamNotFound
	}
	return w, err
}

var ErrWorkStreamNotFound = errors.New("work stream not found")

func (s *Store) CreateWorkStream(ctx context.Context, in WorkStreamInput) (WorkStream, error) {
	if in.ProjectID == nil || in.Title == nil || strings.TrimSpace(*in.Title) == "" {
		return WorkStream{}, &Refusal{Msg: "a work stream needs a project and a title"}
	}
	plan, branch := "", ""
	if in.Plan != nil {
		plan = *in.Plan
	}
	if in.Branch != nil {
		branch = *in.Branch
	}
	var id string
	err := s.Pool.QueryRow(ctx, `INSERT INTO work_streams (project_id, title, plan, branch)
		SELECT id, $2, $3, $4 FROM projects WHERE id::text = $1 RETURNING id::text`,
		*in.ProjectID, strings.TrimSpace(*in.Title), plan, branch).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return WorkStream{}, &Refusal{Msg: "no such project"}
	}
	if err != nil {
		return WorkStream{}, err
	}
	return s.WorkStream(ctx, id)
}

func (s *Store) UpdateWorkStream(ctx context.Context, id string, in WorkStreamInput) (WorkStream, error) {
	if _, err := s.WorkStream(ctx, id); err != nil {
		return WorkStream{}, err
	}
	if in.Title != nil && strings.TrimSpace(*in.Title) == "" {
		return WorkStream{}, &Refusal{Msg: "a work stream needs a title"}
	}
	for col, v := range map[string]*string{"title": in.Title, "plan": in.Plan, "branch": in.Branch} {
		if v == nil {
			continue
		}
		val := *v
		if col == "title" {
			val = strings.TrimSpace(val)
		}
		if _, err := s.Pool.Exec(ctx, `UPDATE work_streams SET `+col+` = $2, updated_at = now() WHERE id::text = $1`, id, val); err != nil {
			return WorkStream{}, err
		}
	}
	return s.WorkStream(ctx, id)
}

type Escalation struct {
	ID         string     `json:"id"`
	AttemptID  string     `json:"attemptId"`
	Phase      string     `json:"phase"`
	Question   string     `json:"question"`
	Answer     string     `json:"answer"`
	AskedAt    time.Time  `json:"askedAt"`
	AnsweredAt *time.Time `json:"answeredAt"`
}

// Escalations lists a ticket's questions, open ones first.
func (s *Store) Escalations(ctx context.Context, ticketID string) ([]Escalation, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id::text, attempt_id::text, phase_key, question, answer, asked_at, answered_at
		FROM escalations WHERE ticket_id::text = $1 ORDER BY answered_at IS NOT NULL, asked_at DESC`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Escalation{}
	for rows.Next() {
		var e Escalation
		if err := rows.Scan(&e.ID, &e.AttemptID, &e.Phase, &e.Question, &e.Answer, &e.AskedAt, &e.AnsweredAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
