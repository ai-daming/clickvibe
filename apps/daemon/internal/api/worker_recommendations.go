package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
)

func workerAdmin(w http.ResponseWriter, r *http.Request) bool {
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := webauth.VerifiedAdmin(r.Context()); !ok {
		writeError(w, 403, "admin_required", "Worker recommendations require an administrator signed in to Web Console")
		return false
	}
	return true
}

func (s *server) handleWorkerRecommendations(w http.ResponseWriter, r *http.Request) {
	if !workerAdmin(w, r) {
		return
	}
	query := r.URL.Query()
	var offset int64
	var err error
	if query.Has("offset") {
		offset, err = strconv.ParseInt(query.Get("offset"), 10, 64)
	}
	if err != nil || offset < 0 {
		writeError(w, 400, "invalid_offset", "Worker history: expected a nonnegative offset")
		return
	}
	var result any
	if key := r.PathValue("id"); key != "" {
		id, parseErr := strconv.ParseInt(key, 10, 64)
		if parseErr != nil || id <= 0 {
			writeError(w, 400, "invalid_id", "Worker history: invalid recommendation ID")
			return
		}
		result, err = s.store.RecommendationHistory(r.Context(), id, offset)
	} else {
		status := query.Get("status")
		if status == "" {
			status = "pending"
		}
		if status != "pending" && status != "approved" && status != "declined" {
			writeError(w, 400, "invalid_status", "Worker recommendations: invalid status")
			return
		}
		result, err = s.store.WorkerRecommendations(r.Context(), status, offset)
	}
	if err != nil {
		workerReviewError(w, "read Worker recommendations", err)
		return
	}
	writeJSON(w, 200, result)
}

func (s *server) handleWorkerDecision(w http.ResponseWriter, r *http.Request) {
	if !workerAdmin(w, r) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	decision := r.PathValue("decision")
	if err != nil || id <= 0 || (decision != "approved" && decision != "declined") {
		writeError(w, 400, "invalid_decision", "Worker decision: expected a recommendation ID and approved or declined")
		return
	}
	if err := s.store.DecideWorker(r.Context(), id, decision); err != nil {
		workerReviewError(w, "save Worker decision", err)
		return
	}
	writeJSON(w, 200, map[string]string{"status": decision})
}

func workerReviewError(w http.ResponseWriter, phase string, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, 404, "not_found", phase+": recommendation not found")
	case errors.Is(err, store.ErrConflict):
		writeError(w, 409, "conflict", phase+": already decided; refresh the list")
	default:
		writeError(w, 500, "internal", phase+": "+github.SummarizeDiagnostic(err.Error()))
	}
}
