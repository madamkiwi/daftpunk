package server

import (
	"errors"
	"net/http"

	"github.com/madamkiwi/daftpunk/internal/api"
	"github.com/madamkiwi/daftpunk/internal/ghsync"
)

func failSync(w http.ResponseWriter, err error) {
	var in *ghsync.InputError
	switch {
	case errors.As(err, &in):
		writeError(w, http.StatusBadRequest, in.Msg)
	case errors.Is(err, ghsync.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *handlers) ListAvailableProjects(w http.ResponseWriter, r *http.Request) {
	list, err := h.app.Sync.Gh.ListProjects(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) GetSyncStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.app.Sync.Statuses())
}

func (h *handlers) RunSync(w http.ResponseWriter, r *http.Request) {
	res, err := h.app.Sync.RunOnce(r.Context())
	if err != nil {
		failSync(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *handlers) ListProjects(w http.ResponseWriter, r *http.Request, p api.ListProjectsParams) {
	list, err := h.app.Sync.ListProjects(r.Context(), p.All != nil && *p.All)
	if err != nil {
		failSync(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) GetProject(w http.ResponseWriter, r *http.Request, id string) {
	p, err := h.app.Sync.GetProject(r.Context(), id)
	if err != nil {
		failSync(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *handlers) UpdateProject(w http.ResponseWriter, r *http.Request, id string) {
	var body api.ProjectPatch
	if !decode(w, r, &body) {
		return
	}
	patch := ghsync.ProjectPatch{PrimaryRepo: body.PrimaryRepo, DispatchEnabled: body.DispatchEnabled}
	if body.StateMap != nil {
		m := make(map[string]string, len(*body.StateMap))
		for k, v := range *body.StateMap {
			m[k] = string(v)
		}
		patch.StateMap = &m
	}
	if body.LabelRules != nil {
		rules := make([]ghsync.LabelRule, len(*body.LabelRules))
		for i, r := range *body.LabelRules {
			rules[i] = ghsync.LabelRule{Label: r.Label, WorkflowID: r.WorkflowId}
		}
		patch.LabelRules = &rules
	}
	p, err := h.app.Sync.UpdateProject(r.Context(), id, patch)
	if err != nil {
		failSync(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *handlers) ListTickets(w http.ResponseWriter, r *http.Request, p api.ListTicketsParams) {
	f := ghsync.TicketFilter{}
	if p.ProjectId != nil {
		f.ProjectID = *p.ProjectId
	}
	if p.State != nil {
		f.State = string(*p.State)
	}
	if p.Kind != nil {
		f.Kind = string(*p.Kind)
	}
	if p.Q != nil {
		f.Query = *p.Q
	}
	if p.Removed != nil {
		f.Removed = *p.Removed
	}
	if p.Limit != nil {
		f.Limit = *p.Limit
	}
	list, err := h.app.Sync.ListTickets(r.Context(), f)
	if err != nil {
		failSync(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) GetTicket(w http.ResponseWriter, r *http.Request, id string) {
	t, err := h.app.Sync.GetTicket(r.Context(), id)
	if err != nil {
		failSync(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *handlers) CreateTicket(w http.ResponseWriter, r *http.Request, projectID string) {
	var b api.NewTicket
	if !decode(w, r, &b) {
		return
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	in := ghsync.NewTicket{ProjectID: projectID, Repo: str(b.Repo), Title: b.Title, Objective: str(b.Objective),
		Context: str(b.Context), Before: str(b.Before), After: str(b.After), SuccessCriteria: str(b.SuccessCriteria),
		AcceptanceTest: str(b.AcceptanceTest), Type: str(b.Type)}
	if b.Priority != nil {
		in.Priority = string(*b.Priority)
	}
	id, err := h.app.Sync.CreateTicket(r.Context(), in)
	if err != nil {
		failSync(w, err)
		return
	}
	t, err := h.app.Sync.GetTicket(r.Context(), id)
	if err != nil {
		failSync(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, t)
}

func (h *handlers) RetryFiling(w http.ResponseWriter, r *http.Request, id string) {
	if err := h.app.Sync.RetryFiling(r.Context(), id); err != nil {
		failSync(w, err)
		return
	}
	t, err := h.app.Sync.GetTicket(r.Context(), id)
	if err != nil {
		failSync(w, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}
