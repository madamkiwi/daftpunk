package server

import (
	"errors"
	"net/http"

	"github.com/madamkiwi/daftpunk/internal/api"
	"github.com/madamkiwi/daftpunk/internal/reports"
)

func failReport(w http.ResponseWriter, err error) {
	var in *reports.InputError
	switch {
	case errors.As(err, &in):
		writeError(w, http.StatusBadRequest, in.Msg)
	case errors.Is(err, reports.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, reports.ErrPostingOff):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *handlers) ListReports(w http.ResponseWriter, r *http.Request, projectID string) {
	list, err := h.app.Reports.List(r.Context(), projectID)
	if err != nil {
		failReport(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) PreviewReport(w http.ResponseWriter, r *http.Request, projectID string) {
	p, err := h.app.Reports.Build(r.Context(), projectID)
	if err != nil {
		failReport(w, err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *handlers) PostReport(w http.ResponseWriter, r *http.Request, projectID string) {
	var body api.PostReportJSONBody
	if !decode(w, r, &body) {
		return
	}
	health, note := "", ""
	if body.Health != nil {
		health = string(*body.Health)
	}
	if body.Note != nil {
		note = *body.Note
	}
	rep, err := h.app.Reports.Post(r.Context(), projectID, health, note)
	if err != nil {
		failReport(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, rep)
}

func (h *handlers) RetryReport(w http.ResponseWriter, r *http.Request, reportID string) {
	rep, err := h.app.Reports.Retry(r.Context(), reportID)
	if err != nil {
		failReport(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}
