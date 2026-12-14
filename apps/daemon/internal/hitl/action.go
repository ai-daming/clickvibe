package hitl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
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

	// ActionRetryNow advances one externally waiting task's next attempt to
	// now (issue #454). It is offered on the Control API only and carries no
	// recovery authorization: the pinned ordinary resume action and the
	// pending-effect journal are untouched, exactly like the store
	// primitive it reuses.
	ActionRetryNow = "retry_now"
)

type payload struct {
	Text        string          `json:"text,omitempty"`
	Reply       string          `json:"reply,omitempty"`
	AttentionID *int64          `json:"attention_id,omitempty"`
	Revision    *int64          `json:"revision,omitempty"`
	ReplySource json.RawMessage `json:"reply_source,omitempty"`
	// WaitFirstFailedAt is the guarded cancel's episode pin (issue #455):
	// when the member is present on a cancel — even as null, an empty
	// string or a non-string — it is validated: it must carry the
	// RFC3339Nano first-failure instant the caller read from the task
	// detail's external_wait_episode marker, and nothing but full omission
	// falls back to the legacy guards. Only the cancel action reads the
	// member; every other action ignores it. The raw JSON is kept so
	// presence stays distinguishable from omission — a typed string would
	// collapse null and "" into the omitted shape.
	WaitFirstFailedAt json.RawMessage `json:"wait_first_failed_at,omitempty"`
}

// Apply advances one task and resolves its attention in the caller's transaction.
func Apply(ctx context.Context, tx *store.Tx, id, action, channel string, raw []byte) (store.Task, error) {
	if action == store.ActionReviewTakeover {
		return applyReviewTakeover(ctx, tx, id, channel, raw)
	}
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

	if action == ActionRetryNow {
		return applyRetryNow(tx, id, action, channel)
	}
	task, err := tx.Task(id)
	if err != nil {
		return store.Task{}, err
	}
	var attentionKind, actorKind string
	var retainSlot, bindRecoveryAttention bool
	// The phase the reply was submitted in, plus the phase it would have
	// resumed, recorded verbatim in the mailbox payload for Lead routing.
	originalPhase, originalResume := task.State, task.ResumeState
	switch action {
	case "reply":
		if text == "" {
			return store.Task{}, fmt.Errorf("%w: reply text is required", ErrInvalid)
		}
		switch task.State {
		case store.NeedsInput:
			if handled, specErr := tx.ResumeManualSpec(task, text, channel); specErr != nil || handled {
				if specErr != nil {
					return store.Task{}, specErr
				}
				return tx.Task(id)
			}
			attentionKind = KindNeedsInput
			retainSlot, err = tx.HasRunningWorkers(id)
			if err != nil {
				return store.Task{}, err
			}
		case store.ReadyToMerge:
			attentionKind = KindReadyToMerge
		case store.Queued, store.Running, store.Reviewing:
			// A reply can arrive during the temporary dispatch of an earlier
			// question. Carry the retained blocker into the new mailbox entry.
			open, err := tx.OpenAttention(id)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return store.Task{}, err
			}
			if phase := open.LeadReplyPhase(); phase != "" {
				prior, err := tx.LatestLeadReply(id)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return store.Task{}, err
				}
				if prior.AttentionID != nil && *prior.AttentionID == open.ID {
					attentionKind = phase
					originalPhase, originalResume = prior.Phase, prior.ResumePhase
				}
			}
			if task.State == store.Queued && (task.ResumeState != store.Running || attentionKind == "") {
				return store.Task{}, store.ErrConflict
			}
		default:
			return store.Task{}, store.ErrConflict
		}
		actorKind = store.MailboxHumanReply
		task.ReplyText = text
		if originalPhase == store.ReadyToMerge {
			task.Steering = append(task.Steering, text)
		}
		if task.State == store.NeedsInput || task.State == store.ReadyToMerge {
			task.State, task.ResumeState = store.Queued, store.Running
			if retainSlot {
				task.State, task.ResumeState = store.Running, ""
			}
		}

	case "steer":
		if task.State != store.Running && task.State != store.Reviewing {
			return store.Task{}, store.ErrConflict
		}
		if text == "" {
			return store.Task{}, fmt.Errorf("%w: steering text is required", ErrInvalid)
		}
		task.Steering = append(task.Steering, text)
		if task.State == store.Reviewing {
			actorKind = store.MailboxHumanReply
			task.ReplyText = text
		} else {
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
		if len(input.WaitFirstFailedAt) != 0 {
			// The guarded cancel (issue #455) pins the effect to one wait
			// episode: the row was re-read inside this same transaction
			// above, so checking the parked shape and the persisted episode
			// instant here is atomic with the save below — a concurrent
			// park, claim or clear moves the row first and the CAS rejects
			// the stale cancel. Presence alone triggers validation: null,
			// an empty string, a non-string value or a malformed instant is
			// invalid input, never a silent fall-through to the legacy
			// cancel; the replies are fixed and bounded because the parse
			// error's own text quotes the raw input. Anything that is not a
			// genuine parked wait on the exact episode — ended, active,
			// ordinary queued, journal-only, changed episode — conflicts
			// without a single write.
			var text string
			if err := json.Unmarshal(input.WaitFirstFailedAt, &text); err != nil || text == "" {
				return store.Task{}, fmt.Errorf("%w: wait_first_failed_at, when present, must be a string carrying an RFC3339Nano instant", ErrInvalid)
			}
			instant, err := time.Parse(time.RFC3339Nano, text)
			if err != nil {
				return store.Task{}, fmt.Errorf("%w: wait_first_failed_at is not a valid RFC3339Nano instant", ErrInvalid)
			}
			if !externalWaitWaiting(task) || task.WaitEpisode == nil ||
				!task.WaitEpisode.FirstFailedAt.Equal(instant) {
				return store.Task{}, store.ErrConflict
			}
		}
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
			// A genuinely external-waiting task (issue #454) stays cancellable
			// even with an uncertain journal: the pending-effect journal rides
			// to the terminal state as evidence — every consumer gates on an
			// active state, so a cancelled row's journal can never drive work —
			// while the wait bookkeeping clears through the terminal save. Any
			// other journaled task keeps its conflict: only the wait lifts the
			// guard, never the journal alone.
			if task.PendingEffect != "" && !externalWaitWaiting(task) {
				return store.Task{}, store.ErrConflict
			}
			if input.AttentionID != nil || input.Revision != nil {
				// A cancellation can still bind the exact paused blocker while
				// its natural reply is queued or being discussed.
				attention, err := tx.OpenAttention(id)
				if errors.Is(err, store.ErrNotFound) {
					return store.Task{}, store.ErrConflict
				}
				if err != nil {
					return store.Task{}, err
				}
				if attention.LeadReplyPhase() == "" || task.State == store.WaitingDeps {
					return store.Task{}, store.ErrConflict
				}
				previous, err := tx.LatestLeadReply(id)
				if errors.Is(err, store.ErrNotFound) {
					return store.Task{}, store.ErrConflict
				}
				if err != nil {
					return store.Task{}, err
				}
				if previous.AttentionID == nil || *previous.AttentionID != attention.ID {
					return store.Task{}, store.ErrConflict
				}
				attentionKind = attention.LeadReplyPhase()
			}
		default:
			return store.Task{}, store.ErrConflict
		}
		task.State = store.Cancelled
		task.ReconcileReason, task.ReconcileAction = "", ""
	case "continue":
		// Start the next delivery round of a merged partial delivery
		// (issue #478). The store transition appends the finished round to
		// the history, resets every round-scoped field and the Lead actor,
		// and saves through the ordinary revision-CAS path inside this same
		// transaction, so the shared tail below — built for actions that
		// mutate the snapshot read above — does not apply. Anything that is
		// not a merged partial delivery is refused with the typed
		// continue-unavailable conflict.
		continued, err := tx.ContinuePartialDeliveryRound(id)
		if err != nil {
			return store.Task{}, err
		}
		return continued, nil
	default:
		return store.Task{}, fmt.Errorf("%w: unsupported action", ErrInvalid)
	}

	var attentionID *int64
	if attentionKind != "" {
		attention, err := tx.OpenAttention(id)
		if errors.Is(err, store.ErrNotFound) {
			return store.Task{}, store.ErrConflict
		}
		if err != nil {
			return store.Task{}, err
		}
		if (attention.Kind != attentionKind && attention.LeadReplyPhase() != attentionKind) ||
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
		explicitClose := action == "reply" && attentionKind == KindNeedsInput &&
			(channel == ChannelControlAPI || channel == ChannelGitHubComment) && store.IsNoChangesConfirmation(text)
		if action != "reply" || explicitClose {
			if err := tx.ResolveAttention(attention, channel, text); err != nil {
				return store.Task{}, err
			}
		}
		if explicitClose {
			task.BaseDriftRounds = 0
			if originalResume != store.Reviewing {
				task.ConsecutiveDesignTrips = 0
			}
		}
		attentionID = &attention.ID
	}
	if action == reconcile.Cancel && attentionKind == "" {
		attention, err := tx.OpenAttention(task.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return store.Task{}, err
		}
		if attention.LeadReplyPhase() != "" {
			if err := tx.ResolveAttention(attention, channel, action); err != nil {
				return store.Task{}, err
			}
		}
	}
	if actorKind != "" {
		reply := store.LeadReply{Message: text, Phase: originalPhase, ResumePhase: originalResume, AttentionID: attentionID}
		if channel == ChannelControlAPI || channel == ChannelGitHubComment {
			reply.Channel = channel
		}
		if err := mailLeadReply(tx, id, actorKind, reply); err != nil {
			return store.Task{}, err
		}
	}
	if action == "reply" {
		reply := displayReply(channel, input.ReplySource, text)
		if retainSlot {
			err = tx.SaveRetainedWorkerReply(&task, reply)
		} else {
			err = tx.SaveTaskWithHumanReply(&task, reply)
		}
	} else {
		err = tx.SaveTask(&task)
	}
	if err != nil {
		return store.Task{}, err
	}
	return task, nil
}

// externalWaitWaiting reports the same genuine-wait eligibility as
// store.RetryExternalWait: the parked overlay and the persisted due instant
// must both be present, because admission clears them together. Anything
// else — an active attempt, a fresh queued task, a half-cleared shape — is
// not waiting and keeps the plain cancel guards.
func externalWaitWaiting(task store.Task) bool {
	return task.State == store.Queued && task.ExternalWait != nil && !task.WaitDue.IsZero()
}

// applyRetryNow reuses store.Tx.RetryExternalWait inside the caller's
// transaction, so the Control API's durable idempotency journal and the
// retry commit atomically (the Store-level wrapper opens its own
// transaction and cannot nest). Only a genuinely waiting task is eligible;
// a replayed request never reaches the mutation again. The parked overlay's
// ordinary resume action and any pending-effect journal survive untouched:
// a retry is never a recovery authorization.
func applyRetryNow(tx *store.Tx, id, action, channel string) (store.Task, error) {
	if channel != ChannelControlAPI {
		return store.Task{}, fmt.Errorf("%w: %s is only offered on the Control API", ErrInvalid, action)
	}
	task, err := tx.RetryExternalWait(id, time.Now().UTC())
	if err != nil {
		return store.Task{}, err
	}
	return task, nil
}

func mailLeadReply(tx *store.Tx, taskID, kind string, reply store.LeadReply) error {
	leadID := store.LeadActorID(taskID)
	lead, err := tx.Actor(taskID, leadID)
	if errors.Is(err, store.ErrNotFound) && (kind == store.MailboxHumanReply || kind == store.MailboxIndependentReview) {
		// Legacy tasks can predate the Lead actor. Reserve its stable ID
		// with the mailbox entry; the controller binds its worktree.
		lead = store.Actor{ID: leadID, TaskID: taskID, Role: "lead", Label: "lead", State: store.ActorIdle}
		err = tx.CreateActor(&lead)
	} else if errors.Is(err, store.ErrNotFound) {
		// Running steering is also retained in Task.Steering.
		return nil
	}
	if err != nil {
		return err
	}
	if lead.State == store.ActorClosed {
		return fmt.Errorf("%w: task Lead is closed", store.ErrConflict)
	}
	if kind != store.MailboxHumanReply {
		reply = store.LeadReply{Message: reply.Message}
	}
	body, err := json.Marshal(reply)
	if err != nil {
		return err
	}
	_, err = tx.EnqueueActorMessage(store.ActorMessage{TaskID: taskID, ToActorID: leadID, Kind: kind, Payload: body})
	return err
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
	case reconcile.Push, reconcile.CreatePR, reconcile.UpdatePRBody, reconcile.UpdateGitHubMetadata:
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
