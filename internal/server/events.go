package server

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/madamkiwi/daftpunk/internal/overview"
)

// StreamEvents is the single live update stream. It carries topic names only, never data, and
// has no replay: a browser that reconnects refetches what it shows.
func (h *handlers) StreamEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}
	events, cancel := h.app.Activity.Subscribe()
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, ": connected\n\n")
	flusher.Flush()
	keepAlive := time.NewTicker(25 * time.Second)
	defer keepAlive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case topics, open := <-events:
			if !open {
				return // the server is shutting down
			}
			fmt.Fprintf(w, "event: topics\ndata: %s\n\n", strings.Join(topics, ","))
			flusher.Flush()
		case <-keepAlive.C:
			fmt.Fprint(w, ": keep-alive\n\n")
			flusher.Flush()
		}
	}
}

func (h *handlers) GetOverview(w http.ResponseWriter, r *http.Request) {
	o, err := overview.Build(r.Context(), overview.Deps{Pool: h.app.Pool, Tracker: h.app.Tracker,
		Limiter: h.app.Limiter, Gate: h.app.Gate, Settings: h.app.Settings})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, o)
}
