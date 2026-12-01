package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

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
	var attentionKind string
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
			if task.BudgetExceeded != "" {
				task.RenewBudget(time.Now())
			}
			task.ReplyText = text
		case store.ReadyToMerge:
			attentionKind = KindReadyToMerge
			task.Steering = append(task.Steering, text)
			task.ResumeState = store.Running
			task.ReviewedSHA, task.ApprovedSHA = "", ""
		default:
			return store.Task{}, store.ErrConflict
		}
		task.State = store.Queued
	case "steer":
		if task.State != store.Running && task.State != store.Reviewing {
			return store.Task{}, store.ErrConflict
		}
		if text == "" {
			return store.Task{}, fmt.Errorf("%w: steering text is required", ErrInvalid)
		}
		task.Steering = append(task.Steering, text)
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
		attentionKind = KindReconcileRequired
		task.State, task.ResumeState, task.ReconcileAction = store.Queued, recoveryStage(task), action
		if task.BudgetExceeded != "" {
			task.RenewBudget(time.Now())
		}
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
		case store.Queued, store.WaitingDeps:
			if input.AttentionID != nil || input.Revision != nil {
				return store.Task{}, store.ErrConflict
			}
		default:
			return store.Task{}, store.ErrConflict
		}
		task.State = store.Cancelled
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
	if err := tx.SaveTask(&task); err != nil {
		return store.Task{}, err
	}
	return task, nil
}

func recoveryStage(task store.Task) string {
	switch {
	case strings.HasPrefix(task.PendingEffect, "merge:"):
		return store.Merging
	case strings.HasPrefix(task.PendingEffect, "push:"), strings.HasPrefix(task.PendingEffect, "create_pr:"):
		return store.Running
	case task.ResumeState != "":
		return task.ResumeState
	case task.PRNumber > 0:
		return store.Reviewing
	default:
		return store.Running
	}
}
