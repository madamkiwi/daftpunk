package server

import (
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/madamkiwi/daftpunk/internal/api"
	"github.com/madamkiwi/daftpunk/internal/review"
)

func failReview(w http.ResponseWriter, err error) {
	var in *review.InputError
	switch {
	case errors.As(err, &in):
		writeError(w, http.StatusBadRequest, in.Msg)
	case errors.Is(err, review.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, review.ErrInvalidState):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (h *handlers) ListReviews(w http.ResponseWriter, r *http.Request, p api.ListReviewsParams) {
	status, limit := "", 100
	if p.Status != nil {
		status = *p.Status
	}
	if p.Limit != nil {
		limit = *p.Limit
	}
	list, err := h.app.Reviews.List(r.Context(), status, limit)
	if err != nil {
		failReview(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) CreateReviews(w http.ResponseWriter, r *http.Request) {
	var in api.CreateReviewsJSONBody
	if !decode(w, r, &in) {
		return
	}
	var links []string
	for _, l := range in.Links {
		if l = strings.TrimSpace(l); l != "" {
			links = append(links, l)
		}
	}
	if len(links) == 0 {
		writeError(w, http.StatusBadRequest, "links must contain at least one pull request address")
		return
	}
	dryRun := true // safe by default: posting needs an explicit false and the publish setting
	if in.DryRun != nil {
		dryRun = *in.DryRun
	}
	out, err := h.app.Reviews.Enqueue(r.Context(), links, dryRun)
	if err != nil {
		failReview(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (h *handlers) GetReview(w http.ResponseWriter, r *http.Request, id string) {
	out, err := h.app.Reviews.Get(r.Context(), id)
	if err != nil {
		failReview(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) StopReview(w http.ResponseWriter, r *http.Request, id string) {
	out, err := h.app.Reviews.StopReview(r.Context(), id)
	if err != nil {
		failReview(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) ResumeReview(w http.ResponseWriter, r *http.Request, id string) {
	out, err := h.app.Reviews.Resume(r.Context(), id)
	if err != nil {
		failReview(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) PrioritizeReview(w http.ResponseWriter, r *http.Request, id string) {
	out, err := h.app.Reviews.Prioritize(r.Context(), id)
	if err != nil {
		failReview(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *handlers) RerunReview(w http.ResponseWriter, r *http.Request, id string) {
	var in api.RerunReviewJSONBody
	if r.ContentLength != 0 {
		body, _ := io.ReadAll(io.LimitReader(r.Body, maxBody))
		if len(strings.TrimSpace(string(body))) > 0 {
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			if !decode(w, r, &in) {
				return
			}
		}
	}
	dryRun := true
	if in.DryRun != nil {
		dryRun = *in.DryRun
	}
	out, err := h.app.Reviews.Rerun(r.Context(), id, dryRun)
	if err != nil {
		failReview(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// --- review intake and feedback

func (h *handlers) GetIntake(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.app.Reviews.LastIntake())
}

func (h *handlers) RunIntake(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.app.Reviews.RunIntake(r.Context()))
}

func (h *handlers) ListFeedback(w http.ResponseWriter, r *http.Request, p api.ListFeedbackParams) {
	status, limit := "", 100
	if p.Status != nil {
		if !p.Status.Valid() {
			writeError(w, http.StatusBadRequest, "status must be new or acknowledged")
			return
		}
		status = string(*p.Status)
	}
	if p.Limit != nil {
		limit = *p.Limit
	}
	list, err := h.app.Reviews.ListFeedback(r.Context(), status, limit)
	if err != nil {
		failReview(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (h *handlers) AcknowledgeFeedback(w http.ResponseWriter, r *http.Request, id string) {
	f, err := h.app.Reviews.AcknowledgeFeedback(r.Context(), id)
	if errors.Is(err, review.ErrFeedbackNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		failReview(w, err)
		return
	}
	writeJSON(w, http.StatusOK, f)
}
