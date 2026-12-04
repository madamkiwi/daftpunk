package server

import (
	"errors"
	"net/http"

	"github.com/madamkiwi/daftpunk/internal/api"
	"github.com/madamkiwi/daftpunk/internal/planner"
)

func failPlanner(w http.ResponseWriter, err error) {
	var in *planner.InputError
	switch {
	case errors.As(err, &in):
		writeError(w, http.StatusBadRequest, in.Msg)
	case errors.Is(err, planner.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, planner.ErrBusy):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *handlers) GetPlanner(w http.ResponseWriter, r *http.Request, projectID string) {
	v, err := h.app.Planner.Get(r.Context(), projectID)
	if err != nil {
		failPlanner(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (h *handlers) SendPlannerMessage(w http.ResponseWriter, r *http.Request, projectID string) {
	var body api.SendPlannerMessageJSONBody
	if !decode(w, r, &body) {
		return
	}
	v, err := h.app.Planner.Send(r.Context(), projectID, body.Body)
	if err != nil {
		failPlanner(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, v)
}
