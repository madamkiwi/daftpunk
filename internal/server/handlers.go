package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/madamkiwi/daftpunk/internal/api"
	"github.com/madamkiwi/daftpunk/internal/prompts"
	"github.com/madamkiwi/daftpunk/internal/runs"
	"github.com/madamkiwi/daftpunk/internal/settings"
	"github.com/madamkiwi/daftpunk/internal/startup"
)

// handlers implements the generated api.ServerInterface.
type handlers struct{ app *startup.App }

var _ api.ServerInterface = (*handlers)(nil)

const maxBody = 1 << 20

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, maxBody))
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "request body is not valid JSON: "+err.Error())
		return false
	}
	return true
}

// fail maps domain errors to HTTP responses in one place.
func fail(w http.ResponseWriter, err error) {
	var verr *settings.ValidationError
	switch {
	case errors.As(err, &verr):
		writeError(w, http.StatusBadRequest, "invalid request", verr.Problems...)
	case errors.Is(err, settings.ErrNotFound), errors.Is(err, runs.ErrNotFound), errors.Is(err, prompts.ErrUnknownPrompt):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, settings.ErrWorkerInUse), errors.Is(err, settings.ErrWorkerConflict):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *handlers) GetSystem(w http.ResponseWriter, r *http.Request) {
	inUse, max := h.app.Limiter.Stats()
	writeJSON(w, http.StatusOK, map[string]any{
		"gh":      h.app.Gh,
		"claude":  h.app.Claude,
		"harness": map[string]int{"running": inUse, "limit": max},
		"usage":   h.app.Gate.State(),
	})
}

func (h *handlers) settingsEnvelope() map[string]any {
	return map[string]any{"stored": h.app.Settings.Stored(), "settings": h.app.Settings.Get()}
}

func (h *handlers) GetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.settingsEnvelope())
}

func (h *handlers) PatchSettings(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := h.app.Settings.Patch(r.Context(), body); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, h.settingsEnvelope())
}

func workerFromInput(in api.WorkerInput) settings.Worker {
	w := settings.Worker{Name: in.Name, Model: in.Model, Enabled: true, MaxBudgetUSD: in.MaxBudgetUsd}
	if in.Effort != nil {
		w.Effort = string(*in.Effort)
	}
	if in.Enabled != nil {
		w.Enabled = *in.Enabled
	}
	if in.FallbackModel != nil {
		w.FallbackModel = *in.FallbackModel
	}
	if in.Instructions != nil {
		w.Instructions = *in.Instructions
	}
	if in.Tools != nil {
		w.Tools = *in.Tools
	}
	return w
}

func (h *handlers) ListWorkers(w http.ResponseWriter, r *http.Request) {
	list, err := h.app.Workers.List(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) CreateWorker(w http.ResponseWriter, r *http.Request) {
	var in api.WorkerInput
	if !decode(w, r, &in) {
		return
	}
	out, err := h.app.Workers.Create(r.Context(), workerFromInput(in))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (h *handlers) GetWorker(w http.ResponseWriter, r *http.Request, id string) {
	out, err := h.app.Workers.Get(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) UpdateWorker(w http.ResponseWriter, r *http.Request, id string) {
	var in api.WorkerInput
	if !decode(w, r, &in) {
		return
	}
	out, err := h.app.Workers.Update(r.Context(), id, workerFromInput(in))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) DeleteWorker(w http.ResponseWriter, r *http.Request, id string) {
	if err := h.app.Workers.Delete(r.Context(), id, h.app.Settings.Get()); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handlers) ListPrompts(w http.ResponseWriter, r *http.Request) {
	list, err := h.app.Prompts.List(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) OverridePrompt(w http.ResponseWriter, r *http.Request, key string) {
	var in api.OverridePromptJSONRequestBody
	if !decode(w, r, &in) {
		return
	}
	out, err := h.app.Prompts.Override(r.Context(), key, in.Body)
	if err != nil {
		if errors.Is(err, prompts.ErrUnknownPrompt) {
			fail(w, err)
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) ResetPrompt(w http.ResponseWriter, r *http.Request, key string) {
	out, err := h.app.Prompts.Reset(r.Context(), key)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) ListRuns(w http.ResponseWriter, r *http.Request, params api.ListRunsParams) {
	limit := 100
	if params.Limit != nil {
		limit = *params.Limit
	}
	list, err := h.app.Runs.List(r.Context(), limit)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) GetRun(w http.ResponseWriter, r *http.Request, id string) {
	out, err := h.app.Runs.Get(r.Context(), id)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
