package server

import (
	"context"
	"net/http"

	"github.com/madamkiwi/daftpunk/internal/api"
)

func (h *handlers) GetDispatch(w http.ResponseWriter, r *http.Request) {
	last, running := h.app.Dispatcher.Status()
	writeJSON(w, http.StatusOK, map[string]any{"last": last, "running": running})
}

func (h *handlers) RunDispatch(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.app.Dispatcher.Reconcile(context.WithoutCancel(r.Context())))
}

func (h *handlers) ListEscalations(w http.ResponseWriter, r *http.Request, id string) {
	list, err := h.app.TicketStore.Escalations(r.Context(), id)
	if err != nil {
		failTicket(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) AnswerEscalation(w http.ResponseWriter, r *http.Request, id, escalationID string) {
	var body api.AnswerEscalationJSONBody
	if !decode(w, r, &body) {
		return
	}
	h.step(w, r, id, func(ctx context.Context) error { return h.app.Engine.Answer(ctx, id, escalationID, body.Answer) })
}
