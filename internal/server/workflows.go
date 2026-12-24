package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/madamkiwi/daftpunk/internal/api"
	"github.com/madamkiwi/daftpunk/internal/ghsync"
	"github.com/madamkiwi/daftpunk/internal/tickets"
	"github.com/madamkiwi/daftpunk/internal/workflow"
)

func failTicket(w http.ResponseWriter, err error) {
	var inv *workflow.InvalidError
	var ref *tickets.Refusal
	switch {
	case errors.As(err, &inv):
		writeError(w, http.StatusBadRequest, "invalid workflow", inv.Problems...)
	case errors.Is(err, tickets.ErrNotFound), errors.Is(err, workflow.ErrNotFound), errors.Is(err, ghsync.ErrNotFound),
		errors.Is(err, tickets.ErrWorkStreamNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.As(err, &ref), errors.Is(err, workflow.ErrBuiltin), errors.Is(err, workflow.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

// step runs an engine step and answers with the ticket as it is afterwards.
func (h *handlers) step(w http.ResponseWriter, r *http.Request, id string, fn func(ctx context.Context) error) {
	if err := fn(r.Context()); err != nil {
		failTicket(w, err)
		return
	}
	d, err := h.app.Sync.GetTicket(r.Context(), id)
	if err != nil {
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (h *handlers) UpdateTicketFields(w http.ResponseWriter, r *http.Request, id string) {
	var body api.TicketFieldsPatch
	if !decode(w, r, &body) {
		return
	}
	h.step(w, r, id, func(ctx context.Context) error {
		return h.app.TicketStore.UpdateFields(ctx, id, tickets.FieldsPatch{Objective: body.Objective,
			SuccessCriteria: body.SuccessCriteria, AcceptanceTest: body.AcceptanceTest, Context: body.Context,
			Before: body.Before, After: body.After, WorkStreamID: body.WorkStreamId})
	})
}

func (h *handlers) ListTicketEvents(w http.ResponseWriter, r *http.Request, id string, p api.ListTicketEventsParams) {
	limit := 0
	if p.Limit != nil {
		limit = *p.Limit
	}
	list, err := h.app.TicketStore.Events(r.Context(), id, limit)
	if err != nil {
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) GetTicketWorkflow(w http.ResponseWriter, r *http.Request, id string) {
	tw, err := h.app.Workflows.ForTicket(r.Context(), id)
	if err != nil {
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tw)
}

func (h *handlers) AttachWorkflow(w http.ResponseWriter, r *http.Request, id string) {
	var body api.AttachWorkflowJSONBody
	if !decode(w, r, &body) {
		return
	}
	h.step(w, r, id, func(ctx context.Context) error {
		return h.app.Engine.Attach(ctx, id, body.WorkflowId, tickets.SourceOperator)
	})
}

func (h *handlers) StartTicket(w http.ResponseWriter, r *http.Request, id string) {
	h.step(w, r, id, func(ctx context.Context) error { return h.app.Engine.Start(ctx, id, tickets.SourceOperator) })
}

func (h *handlers) ApprovePhase(w http.ResponseWriter, r *http.Request, id, attemptID string) {
	h.step(w, r, id, func(ctx context.Context) error { return h.app.Engine.Approve(ctx, id, attemptID) })
}

func (h *handlers) RetryPhase(w http.ResponseWriter, r *http.Request, id, attemptID string) {
	h.step(w, r, id, func(ctx context.Context) error { return h.app.Engine.Retry(ctx, id, attemptID) })
}

func (h *handlers) CloseTicket(w http.ResponseWriter, r *http.Request, id string) {
	var body api.CloseTicketJSONBody
	if !decode(w, r, &body) {
		return
	}
	h.step(w, r, id, func(ctx context.Context) error { return h.app.Engine.Close(ctx, id, string(body.Reason)) })
}

func (h *handlers) ReopenTicket(w http.ResponseWriter, r *http.Request, id string) {
	h.step(w, r, id, func(ctx context.Context) error { return h.app.Engine.Reopen(ctx, id) })
}

// workflowBody decodes a workflow input with the engine's own phase type, which has the same
// JSON shape as the generated one.
type workflowBody struct {
	Name        *string           `json:"name"`
	Description *string           `json:"description"`
	Phases      *[]workflow.Phase `json:"phases"`
	Archived    *bool             `json:"archived"`
	Queue       *string           `json:"queue"`
}

func (b workflowBody) input() workflow.Input {
	return workflow.Input{Name: b.Name, Description: b.Description, Phases: b.Phases, Archived: b.Archived, Queue: b.Queue}
}

func decodeWorkflow(w http.ResponseWriter, r *http.Request) (workflowBody, bool) {
	var b workflowBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		writeError(w, http.StatusBadRequest, "request body is not a valid workflow: "+err.Error())
		return b, false
	}
	return b, true
}

func (h *handlers) ListWorkflows(w http.ResponseWriter, r *http.Request, p api.ListWorkflowsParams) {
	list, err := h.app.Workflows.List(r.Context(), p.Archived != nil && *p.Archived)
	if err != nil {
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) CreateWorkflow(w http.ResponseWriter, r *http.Request) {
	b, ok := decodeWorkflow(w, r)
	if !ok {
		return
	}
	wf, err := h.app.Workflows.Create(r.Context(), b.input())
	if err != nil {
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, wf)
}

func (h *handlers) GetWorkflow(w http.ResponseWriter, r *http.Request, id string) {
	wf, err := h.app.Workflows.Get(r.Context(), id)
	if err != nil {
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusOK, wf)
}

func (h *handlers) UpdateWorkflow(w http.ResponseWriter, r *http.Request, id string) {
	b, ok := decodeWorkflow(w, r)
	if !ok {
		return
	}
	wf, err := h.app.Workflows.Update(r.Context(), id, b.input())
	if err != nil {
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusOK, wf)
}

func (h *handlers) ListWorkStreams(w http.ResponseWriter, r *http.Request, p api.ListWorkStreamsParams) {
	project := ""
	if p.ProjectId != nil {
		project = *p.ProjectId
	}
	list, err := h.app.TicketStore.WorkStreams(r.Context(), project)
	if err != nil {
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) CreateWorkStream(w http.ResponseWriter, r *http.Request) {
	var body api.WorkStreamInput
	if !decode(w, r, &body) {
		return
	}
	ws, err := h.app.TicketStore.CreateWorkStream(r.Context(), tickets.WorkStreamInput{ProjectID: body.ProjectId,
		Title: body.Title, Plan: body.Plan, Branch: body.Branch})
	if err != nil {
		var ref *tickets.Refusal
		if errors.As(err, &ref) {
			writeError(w, http.StatusBadRequest, ref.Msg)
			return
		}
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, ws)
}

func (h *handlers) UpdateWorkStream(w http.ResponseWriter, r *http.Request, id string) {
	var body api.WorkStreamInput
	if !decode(w, r, &body) {
		return
	}
	ws, err := h.app.TicketStore.UpdateWorkStream(r.Context(), id, tickets.WorkStreamInput{Title: body.Title,
		Plan: body.Plan, Branch: body.Branch})
	if err != nil {
		var ref *tickets.Refusal
		if errors.As(err, &ref) {
			writeError(w, http.StatusBadRequest, ref.Msg)
			return
		}
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ws)
}
