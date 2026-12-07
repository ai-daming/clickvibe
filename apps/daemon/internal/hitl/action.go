package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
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
	Text        string          `json:"text,omitempty"`
	Reply       string          `json:"reply,omitempty"`
	AttentionID *int64          `json:"attention_id,omitempty"`
	Revision    *int64          `json:"revision,omitempty"`
	ReplySource json.RawMessage `json:"reply_source,omitempty"`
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
	var retainSlot, bindRecoveryAttention bool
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
	case reconcile.Resume, reconcile.ResolveUnmerged:
		effect := reconcile.Parse(task.PendingEffect)
		if task.State != store.Reconcile {
			return store.Task{}, store.ErrConflict
		}
		// The shared policy is the single authority: a denied action stays
		// denied, and only a denial for a known-merged phase (close_issue:/
		// verify_merge:) is refined with its inspection-only reason — the
		// merge-replaying resolve_unmerged never applies there.
		if !effect.Allows(action) {
			if action == reconcile.ResolveUnmerged {
				switch effect.Kind {
				case reconcile.CloseIssue:
					return store.Task{}, fmt.Errorf("%w: the PR has already merged; use /resume to recover issue closure", ErrInvalid)
				case reconcile.VerifyMerge:
					return store.Task{}, fmt.Errorf("%w: use /resume to verify the merge commit for the merged PR", ErrInvalid)
				}
			}
			return store.Task{}, store.ErrConflict
		}
		// Only an exact command carried in input.Text interprets to an
		// authorization; a reply-only payload can never confirm, and any
		// other text is not a command for the recorded operation.
		queued := action
		text = strings.TrimSpace(input.Text)
		if text != "" {
			intent, confirmed, ok := effect.Interpret(text)
			if !ok || intent != action {
				return store.Task{}, fmt.Errorf("%w: reply text is not a command advertised for the recorded operation", ErrInvalid)
			}
			if confirmed && intent == reconcile.Resume {
				if input.AttentionID == nil || input.Revision == nil {
					return store.Task{}, fmt.Errorf("%w: explicit recovery requires the live attention id and revision", ErrInvalid)
				}
				queued = effect.ConfirmAction()
				if queued == "" {
					return store.Task{}, store.ErrConflict
				}
				bindRecoveryAttention = true
			}
		}
		runs, err := tx.ActiveRuns(id)
		if err != nil {
			return store.Task{}, err
		}
		if len(runs) != 0 {
			return store.Task{}, fmt.Errorf("%w: prior runs have not been reconciled", store.ErrConflict)
		}
		attentionKind = KindReconcileRequired
		task.State, task.ResumeState, task.ReconcileAction = store.Queued, recoveryStage(task), queued
		// Delivery still needs ReconcileAction to resolve any pending effect.
		task.ReconcileReason = ""
		// Human reconciliation of an indeterminate result is human intervention
		// (§6.3); the task replays its stage with the drift streak cleared.
		task.BaseDriftRounds = 0
	case reconcile.Cancel:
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
			(bindRecoveryAttention && attention.Revision != task.Revision) ||
			(input.AttentionID != nil && *input.AttentionID != attention.ID) ||
			(input.Revision != nil && *input.Revision != attention.Revision) {
			return store.Task{}, store.ErrConflict
		}
		if action == reconcile.Resume && task.ReconcileAction == reconcile.Resume &&
			task.ResumeState == store.Running && isBaseBranchCorrectionPause(task, attention) {
			pristine, err := tx.CanCorrectBaseBranch(task)
			if err != nil {
				return store.Task{}, err
			}
			if pristine {
				task.ReconcileAction = store.ResumeBaseBranchCorrection
			}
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
	if action == "reply" {
		err = tx.SaveTaskWithHumanReply(&task, displayReply(channel, input.ReplySource, text))
	} else {
		err = tx.SaveTask(&task)
	}
	if err != nil {
		return store.Task{}, err
	}
	return task, nil
}

func isBaseBranchCorrectionPause(task store.Task, attention store.Attention) bool {
	if attention.ExternalRefs[store.AttentionBaseBranchCorrectionRef] == "1" {
		return true
	}
	// Pauses created before the correction marker used these fixed messages.
	const prefix = "开发执行阶段暂停，需要核对：invalid target branch"
	if task.BaseBranchError != "" {
		_, ok := strings.CutPrefix(attention.Prompt, prefix+" metadata: ")
		return ok
	}
	return task.BaseBranch != "" &&
		(attention.Prompt == prefix+": use a short Git branch name" ||
			attention.Prompt == prefix+": the task source and target must differ")
}

func displayReply(channel string, marker json.RawMessage, text string) store.HumanReply {
	var source string
	switch channel {
	case ChannelControlAPI:
		source = "web_console"
		var requested string
		if json.Unmarshal(marker, &requested) == nil && requested == "feishu" {
			source = requested
		}
	case ChannelGitHubComment:
		source = ChannelGitHubComment
	}
	fields := strings.FieldsFunc(github.RedactDiagnostic(text), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	})
	summary := strings.Join(fields, " ")
	const limit = 120
	if runes := []rune(summary); len(runes) > limit {
		summary = string(runes[:limit-1]) + "…"
	}
	return store.HumanReply{Source: source, Summary: summary}
}

// EffectPhase maps journaled operations to the daemon phase allowed to recover
// them. Both known-merged phases (verify_merge, close_issue) belong to the
// merging phase: their recovery replays the merge-delivery finalization path
// from the recorded merged identity.
func EffectPhase(kind reconcile.Kind) string {
	switch kind {
	case reconcile.Merge, reconcile.VerifyMerge, reconcile.CloseIssue:
		return store.Merging
	case reconcile.Push, reconcile.CreatePR, reconcile.UpdatePRBody:
		return store.Running
	default:
		return ""
	}
}

func recoveryStage(task store.Task) string {
	if phase := EffectPhase(reconcile.Parse(task.PendingEffect).Kind); phase != "" {
		return phase
	}
	if task.ResumeState != "" {
		return task.ResumeState
	}
	if task.PRNumber > 0 {
		return store.Reviewing
	}
	return store.Running
}
