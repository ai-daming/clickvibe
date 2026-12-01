package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

func (s *server) handleRunLogs(w http.ResponseWriter, r *http.Request) {
	runID, err := strconv.ParseInt(r.PathValue("run_id"), 10, 64)
	if err != nil || runID <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_run_id", "run ID must be a positive integer")
		return
	}
	query := r.URL.Query()
	prompt, err := parseBoolPtr(query.Get("prompt"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_prompt", "prompt must be a boolean")
		return
	}
	offset, err := logQueryInt(query.Get("offset"), 0)
	if err != nil || offset < 0 {
		writeError(w, http.StatusBadRequest, "invalid_offset", "offset must be a non-negative integer")
		return
	}
	limit, err := logQueryInt(query.Get("limit"), 200)
	if err != nil || limit < 1 || limit > 1000 {
		writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 1 and 1000")
		return
	}
	run, err := s.store.Run(r.Context(), r.PathValue("id"), runID)
	if err != nil {
		s.mapError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if prompt != nil && *prompt {
		body, err := runlog.Prompt(s.opts.LogRoot, run)
		if err != nil {
			s.writeLogError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		_, _ = w.Write(body)
		return
	}
	page, err := runlog.Read(s.opts.LogRoot, run, offset, limit)
	if err != nil {
		s.writeLogError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("X-Next-Offset", strconv.Itoa(page.NextOffset))
	w.Header().Set("X-Has-More", strconv.FormatBool(page.HasMore))
	w.WriteHeader(http.StatusOK)
	for _, line := range page.Entries {
		if _, err := w.Write(line); err != nil {
			return
		}
		if _, err := w.Write([]byte{'\n'}); err != nil {
			return
		}
	}
}

func (s *server) writeLogError(w http.ResponseWriter, err error) {
	if errors.Is(err, runlog.ErrNoLog) {
		writeError(w, http.StatusNotFound, "log_not_found", "run log is unavailable")
		return
	}
	s.mapError(w, err)
}

func logQueryInt(value string, defaultValue int) (int, error) {
	if value == "" {
		return defaultValue, nil
	}
	return strconv.Atoi(value)
}
