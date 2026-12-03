package server

import (
	"errors"
	"net/http"

	"github.com/madamkiwi/daftpunk/internal/api"
	"github.com/madamkiwi/daftpunk/internal/sessions"
)

func failSession(w http.ResponseWriter, err error) {
	var in *sessions.InputError
	switch {
	case errors.As(err, &in):
		writeError(w, http.StatusBadRequest, in.Msg)
	case errors.Is(err, sessions.ErrNotFound), errors.Is(err, sessions.ErrLinkNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *handlers) ListSessions(w http.ResponseWriter, r *http.Request, p api.ListSessionsParams) {
	f := sessions.Filter{}
	if p.Origin != nil {
		f.Origin = string(*p.Origin)
	}
	if p.Repo != nil {
		f.Repo = *p.Repo
	}
	if p.Linked != nil {
		f.Linked = *p.Linked
	}
	if p.Q != nil {
		f.Query = *p.Q
	}
	if p.Subagents != nil {
		f.Subagent = *p.Subagents
	}
	if p.Limit != nil {
		f.Limit = *p.Limit
	}
	list, err := h.app.Sessions.List(r.Context(), f)
	if err != nil {
		failSession(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) GetSession(w http.ResponseWriter, r *http.Request, id string) {
	d, err := h.app.Sessions.Get(r.Context(), id)
	if err != nil {
		failSession(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (h *handlers) AddSessionLink(w http.ResponseWriter, r *http.Request, id string) {
	var in api.AddSessionLinkJSONBody
	if !decode(w, r, &in) {
		return
	}
	d, err := h.app.Sessions.AddLink(r.Context(), id, in.Target)
	if err != nil {
		failSession(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (h *handlers) RemoveSessionLink(w http.ResponseWriter, r *http.Request, id string, p api.RemoveSessionLinkParams) {
	d, err := h.app.Sessions.RemoveLink(r.Context(), id, p.Target)
	if err != nil {
		failSession(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (h *handlers) GetCollector(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.app.Sessions.Collector.Last())
}
