package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// handleListTasks serves GET /api/v1/tasks with repo/state/needs_attention
// filters.
func (s *server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	needsAttention, err := parseBoolPtr(q.Get("needs_attention"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_filter", "needs_attention must be a boolean")
		return
	}

	tasks, latest, err := s.store.Tasks(r.Context(), store.Filter{
		Repo:           q.Get("repo"),
		State:          q.Get("state"),
		NeedsAttention: needsAttention,
	})
	if err != nil {
		s.mapError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks, "stream_cursor": strconv.FormatInt(latest, 10)})
}

// taskDetail embeds the task plus its runs and open attention.
type taskDetail struct {
	store.Task
	Runs      []store.Run      `json:"runs"`
	RunTree   []store.RunNode  `json:"run_tree"`
	Attention *store.Attention `json:"attention"`
}

// handleGetTask serves GET /api/v1/tasks/{id}, including runs, the open
// attention entry and the reviewed SHA carried by the task record.
func (s *server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	task, runs, attention, err := s.store.TaskDetails(r.Context(), r.PathValue("id"))
	if err != nil {
		s.mapError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, taskDetail{
		Task: task, Runs: runs, RunTree: store.BuildRunTree(runs), Attention: attention,
	})
}

func (s *server) handleGetTaskRuns(w http.ResponseWriter, r *http.Request) {
	_, runs, _, err := s.store.TaskDetails(r.Context(), r.PathValue("id"))
	if err != nil {
		s.mapError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs, "run_tree": store.BuildRunTree(runs)})
}

// allowedActions are the explicit actions accepted on
// POST /api/v1/tasks/{id}/actions/{action}.
var allowedActions = map[string]bool{
	"approve_merge":    true,
	"resume":           true,
	"resolve_unmerged": true,
	"cancel":           true,
}

// handleTaskAction serves POST /api/v1/tasks/{id}/actions/{action}. Unknown
// actions are rejected before touching the store.
func (s *server) handleTaskAction(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	if !allowedActions[action] {
		writeError(w, http.StatusBadRequest, "invalid_action", "unknown action")
		return
	}
	s.runAction(w, r, action)
}

// taskAction builds a handler for the reply/steer endpoints.
func (s *server) taskAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.runAction(w, r, action)
	}
}

// runAction applies the action durably; the effect and the idempotency
// journal row commit atomically inside the same transaction. On a state
// mismatch ApplyAction returns store.ErrConflict, mapped to 409.
func (s *server) runAction(w http.ResponseWriter, r *http.Request, action string) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "missing task id")
		return
	}

	body, err := readBody(w, r)
	if err != nil {
		s.mapError(w, err)
		return
	}
	if len(body) > 0 && !json.Valid(body) {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return
	}

	s.writeIdempotent(w, r, body, func(ctx context.Context, tx *store.Tx) (writeResult, error) {
		task, err := s.opts.ApplyAction(ctx, tx, id, action, body)
		if err != nil {
			return writeResult{}, err
		}
		return jsonResult(http.StatusOK, map[string]any{"task": task})
	}, nil)
}
