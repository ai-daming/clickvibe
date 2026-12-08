package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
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
	ctx := r.Context()
	branches := make(map[string]string)
	snapshots := make([]taskSnapshot, 0, len(tasks))
	for _, task := range tasks {
		if ctx.Err() != nil {
			return
		}
		snapshots = append(snapshots, taskSnapshot{
			Task: task, DefaultBaseBranch: s.taskDefaultBaseBranch(ctx, task.Repo, branches),
		})
	}
	if ctx.Err() != nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": snapshots, "stream_cursor": strconv.FormatInt(latest, 10)})
}

type taskSnapshot struct {
	store.Task
	DefaultBaseBranch string `json:"default_base_branch"`
}

// taskDetail embeds the task plus its runs and open attention.
type taskDetail struct {
	taskSnapshot
	Runs      []store.Run     `json:"runs"`
	RunTree   []store.RunNode `json:"run_tree"`
	Attention *taskAttention  `json:"attention"`
}

type taskAttention struct {
	store.Attention
	ProtectedPaths *approvalPaths `json:"protected_paths,omitempty"`
}

type approvalPaths struct {
	Paths []string `json:"paths"`
	Total int      `json:"total"`
}

const approvalPathsPreviewBytes = 24 * 1024

// approvalPathPrefix bounds the encoded path array without slicing a filename.
func approvalPathPrefix(paths []string, keepFirst bool) []string {
	used := 2
	for i, path := range paths {
		encoded, _ := json.Marshal(path)
		used += len(encoded) + 1
		if used > approvalPathsPreviewBytes && (!keepFirst || i > 0) {
			return paths[:i]
		}
	}
	return paths
}

func redactedApprovalPaths(paths []string) []string {
	for i, path := range paths {
		paths[i] = github.RedactDiagnostic(path)
	}
	return paths
}

func projectTaskAttention(a *store.Attention) *taskAttention {
	if a == nil {
		return nil
	}
	projected := &taskAttention{Attention: a.WithoutProtectedPaths()}
	if paths := redactedApprovalPaths(a.ProtectedPaths()); len(paths) > 0 {
		projected.ProtectedPaths = &approvalPaths{Paths: approvalPathPrefix(paths, false), Total: len(paths)}
	}
	return projected
}

// handleApprovalPaths reads the persisted evidence for one approval revision.
// start selects a 1-based path index for a small page. An unpaged response
// gives an operator the complete list in machine-readable form.
func (s *server) handleApprovalPaths(w http.ResponseWriter, r *http.Request) {
	revision, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
	if err != nil || revision <= 0 {
		s.mapError(w, ErrInvalid)
		return
	}
	var start int
	if input := r.URL.Query().Get("start"); input != "" {
		start, err = strconv.Atoi(input)
		if err != nil || start < 1 {
			s.mapError(w, ErrInvalid)
			return
		}
	}
	attention, err := s.store.ApprovalAttention(r.Context(), r.PathValue("id"), revision)
	if err != nil {
		s.mapError(w, err)
		return
	}
	paths := attention.ProtectedPaths()
	if len(paths) == 0 || start > len(paths) {
		s.mapError(w, store.ErrNotFound)
		return
	}
	total := len(paths)
	if start > 0 {
		start--
		paths = approvalPathPrefix(redactedApprovalPaths(paths[start:min(start+20, total)]), true)
	} else {
		paths = redactedApprovalPaths(paths)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, approvalPaths{Paths: paths, Total: total})
}

// handleGetTask serves GET /api/v1/tasks/{id}, including runs, the open
// attention entry and the reviewed SHA carried by the task record.
func (s *server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	task, runs, attention, err := s.store.TaskDetails(r.Context(), r.PathValue("id"))
	if err != nil {
		s.mapError(w, err)
		return
	}
	ctx := r.Context()
	branch := s.taskDefaultBaseBranch(ctx, task.Repo, nil)
	if ctx.Err() != nil {
		return
	}
	writeJSON(w, http.StatusOK, taskDetail{
		taskSnapshot: taskSnapshot{Task: task, DefaultBaseBranch: branch},
		Runs:         runs,
		RunTree:      store.BuildRunTree(runs),
		Attention:    projectTaskAttention(attention),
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
