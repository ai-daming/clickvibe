package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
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

// externalWaitEpisode is the read-only projection of the durable wait
// episode on the task detail (issue #455). An empty object proves the
// current daemon definitively has no active episode; first_failed_at
// marks a live episode — parked or mid-attempt — by its first failure
// instant. The field stays off list, event and action payloads, so an
// omitted key reads as an older daemon (compatibility mode), never as
// proof of absence.
type externalWaitEpisode struct {
	FirstFailedAt *time.Time `json:"first_failed_at,omitempty"`
}

// projectExternalWaitEpisode maps the internal episode bookkeeping onto the
// detail-only projection. It reuses the episode already decoded from the
// task row: no extra query or I/O.
func projectExternalWaitEpisode(episode *store.WaitEpisode) *externalWaitEpisode {
	projected := &externalWaitEpisode{}
	if episode != nil {
		first := episode.FirstFailedAt
		projected.FirstFailedAt = &first
	}
	return projected
}

// taskDetail embeds the task plus its runs and open attention.
type taskDetail struct {
	taskSnapshot
	Runs                []store.Run               `json:"runs"`
	RunTree             []store.RunNode           `json:"run_tree"`
	Attention           *taskAttention            `json:"attention"`
	HumanReview         *store.HumanReview        `json:"human_review,omitempty"`
	UnboundReview       bool                      `json:"review_verification_pending,omitempty"`
	LeadReplies         []store.AcceptedLeadReply `json:"lead_replies,omitempty"`
	LeadConversation    bool                      `json:"lead_conversation,omitempty"`
	ExternalWaitEpisode *externalWaitEpisode      `json:"external_wait_episode"`
}

type taskAttention struct {
	store.Attention
	ProtectedPaths *approvalPaths            `json:"protected_paths,omitempty"`
	Verification   *store.ReviewVerification `json:"review_verification,omitempty"`
	ReviewTakeover *store.ReviewTakeover     `json:"review_takeover,omitempty"`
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
	projected := &taskAttention{Attention: a.WithoutProtectedPaths(), ReviewTakeover: a.ReviewTakeover(), Verification: a.ReviewVerification()}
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
	replies, continuing, err := s.taskConversation(ctx, task, attention)
	if err != nil {
		s.mapError(w, err)
		return
	}
	verdict, err := s.store.LatestHumanReview(ctx, task.ID)
	if err != nil {
		s.mapError(w, err)
		return
	}
	branch := s.taskDefaultBaseBranch(ctx, task.Repo, nil)
	if ctx.Err() != nil {
		return
	}
	writeJSON(w, http.StatusOK, taskDetail{
		taskSnapshot:        taskSnapshot{Task: task, DefaultBaseBranch: branch},
		Runs:                runs,
		RunTree:             store.BuildRunTree(runs),
		Attention:           projectTaskAttention(attention),
		HumanReview:         verdict,
		UnboundReview:       task.ReviewedSHA != "" && task.ReviewedIssueDigest == "",
		LeadReplies:         replies,
		LeadConversation:    continuing,
		ExternalWaitEpisode: projectExternalWaitEpisode(task.WaitEpisode),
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
	store.ActionReviewTakeover: true,
	"approve_merge":            true,
	"resume":                   true,
	"resolve_unmerged":         true,
	"cancel":                   true,
	// Issue #454: retry-now advances one externally waiting task's next
	// attempt to now. Authorization matches every other task action:
	// any authenticated Control API caller, no recovery authorization.
	"retry_now": true,
	// Issue #478: continue starts the next delivery round of a merged
	// partial delivery. Authorization matches every other task action.
	"continue": true,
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

	if action == store.ActionReviewTakeover {
		s.runReviewTakeover(w, r, id, body)
		return
	}
	s.writeIdempotent(w, r, body, func(ctx context.Context, tx *store.Tx) (writeResult, error) {
		task, err := s.opts.ApplyAction(ctx, tx, id, action, body)
		if err != nil {
			return writeResult{}, err
		}
		return jsonResult(http.StatusOK, map[string]any{"task": task})
	}, s.taskActionWake(action))
}

// taskActionWake wakes the scheduler after actions that change admission
// timing. Retry-now moves a parked wait's persisted due instant to now, and
// continue re-queues a merged partial delivery, so the immediate admission
// pass applies each; replays skip the callback in writeIdempotent, and other
// task actions never make parked or queued work admissible sooner.
func (s *server) taskActionWake(action string) func() {
	if action != "retry_now" && action != "continue" {
		return nil
	}
	return s.wakeScheduler
}

func (s *server) runReviewTakeover(w http.ResponseWriter, r *http.Request, id string, body []byte) {
	if _, ok := webauth.VerifiedAdmin(r.Context()); !ok {
		writeError(w, http.StatusForbidden, "review_forbidden", store.ErrReviewForbidden.Error())
		return
	}
	input, err := store.ParseReviewSubmission(body)
	if err != nil {
		s.mapError(w, err)
		return
	}
	identity := requestIdentityFor(r, body)
	if identity.key != "" {
		cached, found, err := s.lookupJournalCommitted(r.Context(), identity)
		if err != nil {
			s.mapError(w, err)
			return
		}
		if found {
			writeIdempotentResult(w, r.Method, cached, true)
			return
		}
	}
	task, _, attention, err := s.store.TaskDetails(r.Context(), id)
	if err != nil {
		s.mapError(w, err)
		return
	}
	if attention == nil || !input.Matches(task, *attention) {
		// A concurrent request may have committed after the first lookup.
		s.writeIdempotent(w, r, body, func(context.Context, *store.Tx) (writeResult, error) {
			return writeResult{}, store.ErrReviewStale
		}, nil)
		return
	}
	if s.opts.CheckReviewTakeover == nil || s.opts.ApplyAction == nil {
		writeError(w, http.StatusServiceUnavailable, "review_unavailable", "Review takeover: verification is unavailable. Retry when the daemon is ready.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	observation, err := s.opts.CheckReviewTakeover(ctx, task, input.ReviewBinding)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			s.mapError(w, store.ErrReviewStale)
		} else {
			cause := github.SummarizeDiagnostic(err.Error())
			writeError(w, http.StatusServiceUnavailable, "review_unavailable",
				"Review takeover could not verify the live candidate. Retry after resolving the read failure. "+cause)
		}
		return
	}
	verified := store.WithReviewObservation(r.Context(), observation)
	s.writeIdempotent(w, r.WithContext(verified), body, func(ctx context.Context, tx *store.Tx) (writeResult, error) {
		task, err := s.opts.ApplyAction(ctx, tx, id, store.ActionReviewTakeover, body)
		if err != nil {
			return writeResult{}, err
		}
		attention, err := tx.OpenAttention(id)
		var projected *taskAttention
		if err == nil {
			projected = projectTaskAttention(&attention)
		} else if !errors.Is(err, store.ErrNotFound) {
			return writeResult{}, err
		}
		return jsonResult(http.StatusOK, map[string]any{"task": task, "attention": projected})
	}, s.opts.Wake)
}
