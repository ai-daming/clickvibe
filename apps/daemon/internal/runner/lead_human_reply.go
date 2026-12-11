package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// errLeadTakeOverGate rejects a take_over conclusion aimed at a formal human
// gate: a merge approval or an independent review takeover is only resolved
// by its human submission, never by a Lead verdict.
var errLeadTakeOverGate = errors.New("runner: take_over cannot clear a formal human gate")

// routeLeadAnswer settles the blocker the task temporarily left for dialogue;
// a plain answer returns the task to that blocker with the original Attention,
// approval, and resume phase intact. A take_over or continue_work conclusion
// is the third distinct fact: the Lead explicitly takes the pending ordinary
// question back into its own processing, so the ask is settled once (no human
// authorization recorded) and the task keeps running. Dispatch evidence such
// as a running Worker never consumes an ask on its own, and a merge approval
// or review takeover ask cannot be taken over at all.
func (e *Engine) routeLeadAnswer(tx *store.Tx, origin store.Task, verdict leadResult) error {
	task, err := tx.Task(origin.ID)
	if err != nil {
		return err
	}
	if task.State != store.Running || task.PendingEffect != "" {
		return store.ErrConflict
	}
	if pending, err := tx.HasPendingLeadReply(task.ID); err != nil || pending {
		return err
	}
	reply, err := leadDialogueOrigin(tx, task.ID, verdict.turnID)
	if err != nil {
		return err
	}
	if reply.AttentionID != nil && (reply.Phase == store.ReadyToMerge || reply.Phase == store.NeedsInput) {
		attention, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		if attention.ID != *reply.AttentionID || attention.LeadReplyPhase() != reply.Phase {
			// A reply can cross an explicit recovery boundary in the mailbox.
			// Keep its provenance, but only restore a blocker still owned by
			// the dialogue. A later open blocker is a competing transition.
			if attention.Status == "resolved" {
				origin, err := tx.Attention(task.ID, *reply.AttentionID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				if origin.LeadReplyPhase() == reply.Phase && origin.Status == "resolved" &&
					origin.ResolvedByChannel == "" && origin.Response == "" {
					return nil
				}
			}
			return store.ErrConflict
		}
		if verdict.TakeOver {
			// The conclusion takes the pending ask back: retire only the
			// exact ordinary question this reply was linked to, after the
			// freshness checks above confirmed it is still the live blocker.
			if attention.Kind != store.NeedsInput {
				return errLeadTakeOverGate
			}
			if attention.Status != "open" {
				return nil
			}
			return tx.RetireLeadBlocker(task.ID)
		}
		if reply.Phase == store.ReadyToMerge && task.ReviewedSHA == "" {
			return tx.RetireLeadBlocker(task.ID)
		}
		if verdict.ContinueWork && attention.Status == "open" && attention.Kind == store.NeedsInput &&
			(reply.ResumePhase == store.Running || reply.ResumePhase == "") && task.ResumeState == "" &&
			!attention.HasReviewerCIHandoff() {
			// The human reply already resumed running. Retire only its own
			// question, without treating the dialogue as human approval.
			return tx.ResolveAttention(attention, "", "")
		}
		if attention.Status != "open" {
			if err := tx.ReopenLeadReplyAttention(attention, reply); err != nil {
				return err
			}
		}
		task.State, task.ResumeState = reply.Phase, reply.ResumePhase
		if task.State == store.NeedsInput && task.ResumeState == "" {
			task.ResumeState = store.Running
		}
		if err := tx.SaveLeadWait(&task); err != nil {
			return err
		}
		if attention.Kind == store.AttentionReviewTakeover {
			return tx.RefreshReviewTakeoverRevision(task, attention)
		}
		return nil
	}
	if task.ResumeState != store.Reviewing && reply.Phase != store.Reviewing {
		return nil
	}
	if reviewPriorApproved(task) || task.ReviewReport == "" {
		task.State, task.ResumeState = store.Reviewing, ""
		return tx.SaveTask(&task)
	}
	if prior, err := review.Parse(task.ReviewReport); err == nil && prior.Decision == review.Wait {
		// The Lead completed a dialogue without clearing the review blocker.
		task.State, task.ResumeState = store.NeedsInput, store.Reviewing
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		return tx.NewAttention(task, store.NeedsInput, reviewWaitAttention(prior, &task))
	}
	return nil
}

// leadDialogueOrigin prefers this turn's delivered human inputs. A turn
// deferred behind unread input or a Worker may still carry a retained
// blocker from the earlier reply. For pre-migration running turns only the
// recorded delivery time can link a resolved legacy row to this turn.
func leadDialogueOrigin(tx *store.Tx, taskID string, turnID int64) (store.LeadReply, error) {
	if turnID == 0 {
		reply, err := tx.LastDeliveredLeadReply(taskID)
		if errors.Is(err, store.ErrNotFound) {
			err = nil
		}
		return reply, err
	}
	inputs, err := tx.LeadTurnInputs(taskID, turnID)
	if err != nil {
		return store.LeadReply{}, err
	}
	for i := len(inputs) - 1; i >= 0; i-- {
		if inputs[i].Kind == store.MailboxHumanReply {
			var reply store.LeadReply
			err := json.Unmarshal(inputs[i].Payload, &reply)
			return reply, err
		}
	}
	reply, err := tx.LastDeliveredLeadReply(taskID)
	if errors.Is(err, store.ErrNotFound) {
		return store.LeadReply{}, nil
	}
	if err != nil || reply.AttentionID == nil {
		return store.LeadReply{}, err
	}
	open, err := tx.OpenAttention(taskID)
	if err == nil && open.ID == *reply.AttentionID {
		return reply, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.LeadReply{}, err
	}
	if len(inputs) != 0 {
		return store.LeadReply{}, nil
	}
	return tx.LegacyLeadReplyForTurn(taskID, turnID)
}

// reviewPriorApproved reports whether the task carries a prior review
// approval: either a persisted approved SHA or an APPROVE verdict in the
// recorded review report.
func reviewPriorApproved(task store.Task) bool {
	if task.ApprovedSHA != "" && task.ApprovedSHA == task.ReviewedSHA {
		return true
	}
	verdict, err := review.Parse(task.ReviewReport)
	return err == nil && verdict != nil && verdict.Decision == review.Approve &&
		task.ReviewedSHA != "" && verdict.Baseline == task.ReviewedSHA
}

// enterExplicitReview hands a recorded, unchanged candidate to the review
// phase after an explicit Lead "review" verdict: the workspace must still be
// unchanged, the recorded PR must exist and match the task identity and the
// exact local HEAD, and the candidate must still contain the origin base
// (Done Gate). The task transitions to Reviewing with its review evidence
// cleared for the fresh round while the previous review report and PR body
// are preserved. No new code commit and no remote write happens here.
func (e *Engine) enterExplicitReview(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, before, checkpoint string) error {
	if err := assertUnchangedWorkspace(ctx, e.Worktrees, ws, before); err != nil {
		return err
	}
	if task.PRNumber <= 0 {
		return errors.New("explicit review requires a recorded PR for the existing candidate")
	}
	pr, err := e.readRecordedPR(ctx, task, repo)
	if err != nil {
		return err
	}
	head, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	if pr.State != "open" {
		return e.pauseClosedPR(ctx, task, pr, "关联 PR 需要重新打开后才能复审。")
	}
	latest := ws.BaseSHA
	if repo.GitMergeQueue == nil {
		var drifted bool
		latest, drifted, err = e.gateCandidateAncestry(ctx, task, repo, ws)
		if drifted || err != nil {
			return err
		}
	}
	if _, err := e.convergeOpenPR(ctx, task, repo, pr, head, false, e.GitHub.GetPRLifecycle); err != nil {
		return fmt.Errorf("explicit review: %w", err)
	}
	// A differing recorded head required fresh remote evidence during
	// convergence. Confirm the ancestry-proved tip before freezing it.
	if pr.HeadSHA != head {
		if err := e.gateFrozenBase(ctx, ctx, task, repo, ws, latest); err != nil {
			if errors.Is(err, baseDriftHandled) {
				return nil
			}
			return err
		}
	}
	err = e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Running || current.PendingEffect != "" {
			return store.ErrConflict
		}
		if _, err := checkLeadDeliveryAdmission(ctx, tx, current); err != nil {
			return err
		}
		if current.Revision != task.Revision {
			return store.ErrConflict
		}
		if err := tx.RetireLeadBlocker(task.ID); err != nil {
			return err
		}
		current.State, current.ResumeState = store.Reviewing, ""
		// Fresh review round: clear the recorded review evidence, keep the
		// previous report and PR body, and freeze the verified base.
		current.ReviewedSHA, current.ApprovedSHA = "", ""
		current.ReviewedBaseSHA = latest
		if err := assertUnchangedWorkspace(ctx, e.Worktrees, ws, before); err != nil {
			return err
		}
		return tx.SaveTask(&current)
	})
	if err != nil {
		return err
	}
	*task, err = e.Store.Task(ctx, task.ID)
	if err != nil {
		return err
	}
	// The control phase completed cleanly and the task moved to Reviewing;
	// the checkpoint is no longer needed for this round.
	removeLeadCheckpoint(checkpoint)
	return nil
}
