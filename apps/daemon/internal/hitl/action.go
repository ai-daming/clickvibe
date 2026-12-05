package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// ErrInvalid indicates a malformed or unsupported action.
var ErrInvalid = errors.New("invalid human action")

const (
	ChannelControlAPI    = "control_api"
	ChannelGitHubComment = "github_comment"

	KindNeedsInput        = "needs_input"
	KindReadyToMerge      = "ready_to_merge"
	KindReconcileRequired = "reconcile_required"
)

type payload struct {
	Text        string `json:"text,omitempty"`
	Reply       string `json:"reply,omitempty"`
	AttentionID *int64 `json:"attention_id,omitempty"`
	Revision    *int64 `json:"revision,omitempty"`
}

// Apply advances one task and resolves its attention in the caller's transaction.
func Apply(_ context.Context, tx *store.Tx, id, action, channel string, raw []byte) (store.Task, error) {
	var input payload
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &input); err != nil {
			return store.Task{}, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	text := strings.TrimSpace(input.Text)
	if text == "" {
		text = strings.TrimSpace(input.Reply)
	}

	task, err := tx.Task(id)
	if err != nil {
		return store.Task{}, err
	}
	var attentionKind, actorKind string
	var retainSlot bool
	switch action {
	case "reply":
		if text == "" {
			return store.Task{}, fmt.Errorf("%w: reply text is required", ErrInvalid)
		}
		switch task.State {
		case store.NeedsInput:
			attentionKind = KindNeedsInput
			if task.ResumeState == "" {
				task.ResumeState = store.Running
			}
			task.ReplyText = text
			// Leaving needs_input is human recovery (daemon.md §6.3): a drift
			// pause cleared here starts a fresh consecutive-drift count.
			task.BaseDriftRounds = 0
			if task.ResumeState == store.Running {
				// Start a new streak while retaining the review and its round count.
				task.ConsecutiveDesignTrips = 0
				actorKind = "human_reply"
				retainSlot, err = tx.HasRunningWorkers(id)
				if err != nil {
					return store.Task{}, err
				}
			}
		case store.ReadyToMerge:
			attentionKind = KindReadyToMerge
			task.Steering = append(task.Steering, text)
			task.ResumeState = store.Running
			task.ReviewedSHA, task.ApprovedSHA = "", ""
			// Human rework from the merge queue is human intervention (§6.3);
			// unlike approve_merge it restarts the delivery loop, so the
			// consecutive-drift streak no longer applies.
			task.BaseDriftRounds = 0
		default:
			return store.Task{}, store.ErrConflict
		}
		task.State = store.Queued
		if retainSlot {
			task.State, task.ResumeState = store.Running, ""
		}
	case "steer":
		if task.State != store.Running && task.State != store.Reviewing {
			return store.Task{}, store.ErrConflict
		}
		if text == "" {
			return store.Task{}, fmt.Errorf("%w: steering text is required", ErrInvalid)
		}
		task.Steering = append(task.Steering, text)
		if task.State == store.Running {
			actorKind = "steer"
		}
	case "approve_merge":
		if task.State != store.ReadyToMerge || task.ReviewedSHA == "" {
			return store.Task{}, store.ErrConflict
		}
		attentionKind = KindReadyToMerge
		task.State, task.ResumeState = store.Queued, store.Merging
		task.ApprovedSHA = task.ReviewedSHA
	case "resume", "resolve_unmerged":
		if task.State != store.Reconcile {
			return store.Task{}, store.ErrConflict
		}
		if action == "resolve_unmerged" && mergedEffectPending(task.PendingEffect) {
			if strings.HasPrefix(task.PendingEffect, "close_issue:") {
				return store.Task{}, fmt.Errorf("%w: the PR has already merged; use /resume to recover issue closure", ErrInvalid)
			}
			return store.Task{}, fmt.Errorf("%w: use /resume to verify the merge commit for the merged PR", ErrInvalid)
		}
		attentionKind = KindReconcileRequired
		task.State, task.ResumeState, task.ReconcileAction = store.Queued, recoveryStage(task), action
		// Delivery still needs ReconcileAction to resolve any pending effect.
		task.ReconcileReason = ""
		// Human reconciliation of an indeterminate result is human intervention
		// (§6.3); the task replays its stage with the drift streak cleared.
		task.BaseDriftRounds = 0
	case "cancel":
		switch task.State {
		case store.NeedsInput:
			attentionKind = KindNeedsInput
		case store.ReadyToMerge:
			attentionKind = KindReadyToMerge
		case store.Reconcile:
			runs, err := tx.ActiveRuns(id)
			if err != nil {
				return store.Task{}, err
			}
			if len(runs) != 0 {
				return store.Task{}, fmt.Errorf("%w: prior runs have not been reconciled", store.ErrConflict)
			}
			attentionKind = KindReconcileRequired
		case store.Running, store.Queued, store.WaitingDeps:
			if task.PendingEffect != "" || input.AttentionID != nil || input.Revision != nil {
				return store.Task{}, store.ErrConflict
			}
		default:
			return store.Task{}, store.ErrConflict
		}
		task.State = store.Cancelled
		task.ReconcileReason, task.ReconcileAction = "", ""
	default:
		return store.Task{}, fmt.Errorf("%w: unsupported action", ErrInvalid)
	}

	if attentionKind != "" {
		attention, err := tx.OpenAttention(id)
		if errors.Is(err, store.ErrNotFound) {
			return store.Task{}, store.ErrConflict
		}
		if err != nil {
			return store.Task{}, err
		}
		if attention.Kind != attentionKind ||
			(input.AttentionID != nil && *input.AttentionID != attention.ID) ||
			(input.Revision != nil && *input.Revision != attention.Revision) {
			return store.Task{}, store.ErrConflict
		}
		if text == "" {
			text = action
		}
		if err := tx.ResolveAttention(attention, channel, text); err != nil {
			return store.Task{}, err
		}
	}
	if actorKind != "" {
		lead, err := tx.Actor(id, store.LeadActorID(id))
		if err == nil && lead.State != "closed" {
			body, err := json.Marshal(map[string]string{"message": text})
			if err != nil {
				return store.Task{}, err
			}
			if _, err := tx.EnqueueActorMessage(store.ActorMessage{TaskID: id, ToActorID: lead.ID, Kind: actorKind, Payload: body}); err != nil {
				return store.Task{}, err
			}
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			return store.Task{}, err
		}
	}
	if err := tx.SaveTask(&task); err != nil {
		return store.Task{}, err
	}
	return task, nil
}

// mergedEffectPending reports whether the pending effect is a known-merged
// phase (close_issue:/verify_merge:): inspection-only, so the merge-replaying
// resolve_unmerged never applies.
func mergedEffectPending(pendingEffect string) bool {
	return strings.HasPrefix(pendingEffect, "close_issue:") || strings.HasPrefix(pendingEffect, "verify_merge:")
}

func recoveryStage(task store.Task) string {
	switch {
	case strings.HasPrefix(task.PendingEffect, "merge:"), strings.HasPrefix(task.PendingEffect, "verify_merge:"),
		strings.HasPrefix(task.PendingEffect, "close_issue:"):
		return store.Merging
	case strings.HasPrefix(task.PendingEffect, "push:"), strings.HasPrefix(task.PendingEffect, "create_pr:"),
		strings.HasPrefix(task.PendingEffect, "update_pr_body:"):
		return store.Running
	case task.ResumeState != "":
		return task.ResumeState
	case task.PRNumber > 0:
		return store.Reviewing
	default:
		return store.Running
	}
}
