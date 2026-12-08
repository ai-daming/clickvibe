package runner

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

type leadEffectTurnKey struct{}

// Same-head delivery prepares its plan before the GitHub reads. Recheck the
// inbox in the transaction that journals its first outbound write (or admits
// the result to Review). An existing journal owns its readback.
func firstLeadDeliveryEffect(ctx context.Context, tx *store.Tx, task store.Task) (int64, error) {
	turnID, _ := ctx.Value(leadEffectTurnKey{}).(int64)
	if turnID == 0 || task.PendingEffect != "" {
		return 0, nil
	}
	decision, err := tx.LeadDecision(task.ID, turnID)
	if err != nil {
		return 0, err
	}
	if decision.Status != store.LeadDecisionStarted || decision.Effect != "" {
		return 0, store.ErrConflict
	}
	pending, err := tx.PendingActorMessages(task.ID, store.LeadActorID(task.ID))
	if err != nil {
		return 0, err
	}
	if len(pending) != 0 {
		return 0, errUndeliveredLeadInput
	}
	return turnID, nil
}

// claimLeadDecision checks input again at action admission. A push journals
// its exact candidate in the same transaction as the claim.
func (e *Engine) claimLeadDecision(ctx context.Context, task *store.Task, decision store.LeadDecision, prepare func(*store.Task)) error {
	var updated store.Task
	superseded := false
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		stored, err := tx.LeadDecision(task.ID, decision.TurnID)
		if err != nil {
			return err
		}
		if stored.Status != store.LeadDecisionPending {
			return errLeadDecisionNotClaimed
		}
		pending, err := tx.PendingActorMessages(task.ID, store.LeadActorID(task.ID))
		if err != nil {
			return err
		}
		if len(pending) > 0 || current.State != store.Running {
			superseded, updated = true, current
			return tx.MoveLeadDecision(task.ID, stored.TurnID, stored.Status, store.LeadDecisionSuperseded, "new_input_or_phase_change")
		}
		lead, err := tx.Actor(task.ID, store.LeadActorID(task.ID))
		if err != nil {
			return err
		}
		workers, err := tx.HasRunningWorkers(task.ID)
		if err != nil {
			return err
		}
		turns, err := tx.RecentActorTurns(task.ID, lead.ID)
		if err != nil {
			return err
		}
		if current.PendingEffect != "" || workers || lead.State != store.ActorIdle || lead.LastAction != leadDone ||
			len(turns) == 0 || turns[0].ID != stored.TurnID {
			return store.ErrConflict
		}
		if stored.Action == "done" {
			plan, err := decodeLeadDecision(stored)
			if err != nil {
				return err
			}
			verdict := plan.Verdict
			origin, err := leadDialogueOrigin(tx, task.ID, stored.TurnID)
			if err != nil {
				return err
			}
			if origin.AttentionID != nil && (origin.Phase == store.NeedsInput || origin.Phase == store.ReadyToMerge) {
				current.BaseDriftRounds = 0
				if origin.Phase == store.NeedsInput && origin.ResumePhase != store.Reviewing {
					current.ConsecutiveDesignTrips = 0
				}
			}
			if err := checkLeadGitHubEdits(tx, current, verdict.GitHubEdits, stored.TurnID, true); err != nil {
				return err
			}
			if err := tx.RetireLeadBlocker(task.ID); err != nil {
				return err
			}
			titleOnly := verdict.GitHubEdits != nil && verdict.GitHubEdits.IssueBody == nil &&
				current.ReviewedSHA != "" && strings.TrimSpace(verdict.PRBody) == ""
			if !titleOnly {
				current.ReviewedSHA, current.ApprovedSHA = "", ""
				current.PRBody = verdict.PRBody
				if strings.TrimSpace(current.PRBody) == "" {
					current.PRBody = strings.TrimSpace(verdict.Summary)
				}
			}
		}
		if prepare != nil {
			prepare(&current)
		}
		if stored.Action == "done" || prepare != nil {
			if err := tx.SaveTask(&current); err != nil {
				return err
			}
		}
		if err := tx.MoveLeadDecision(task.ID, stored.TurnID, stored.Status, store.LeadDecisionStarted, ""); err != nil {
			return err
		}
		if current.PendingEffect != "" {
			if err := tx.BindLeadDecisionEffect(task.ID, stored.TurnID, current.PendingEffect); err != nil {
				return err
			}
		}
		updated = current
		return nil
	})
	if err != nil {
		return err
	}
	*task = updated
	if superseded {
		return errLeadDecisionNotClaimed
	}
	return nil
}

func (e *Engine) executeLeadDecision(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	startupPR merge.PullRequest, checkpoint string, turnID int64) error {
	decision, err := e.Store.UnsettledLeadDecision(ctx, task.ID)
	if err != nil {
		return err
	}
	if decision.TurnID != turnID || decision.Status != store.LeadDecisionPending {
		return errLeadDecisionNotClaimed
	}
	plan, err := decodeLeadDecision(decision)
	if err != nil {
		return err
	}
	if plan.Before == "" {
		return errors.New("accepted Lead decision is missing its worktree baseline")
	}
	// Avoid even local preparation if later input is already known.
	if err := e.Store.Change(ctx, func(tx *store.Tx) error {
		pending, err := tx.PendingActorMessages(task.ID, store.LeadActorID(task.ID))
		if err != nil || len(pending) == 0 {
			return err
		}
		if err := tx.MoveLeadDecision(task.ID, turnID, store.LeadDecisionPending, store.LeadDecisionSuperseded, "new_input"); err != nil {
			return err
		}
		decision.Status = store.LeadDecisionSuperseded
		return nil
	}); err != nil || decision.Status == store.LeadDecisionSuperseded {
		return err
	}
	switch decision.Action {
	case "review":
		if err = e.claimLeadDecision(ctx, task, decision, nil); err == nil {
			err = e.enterExplicitReview(ctx, task, repo, ws, plan.Before, checkpoint)
		}
	case "no_changes":
		if err = e.claimLeadDecision(ctx, task, decision, nil); err == nil {
			err = e.concludeNoChanges(ctx, task, repo, ws, plan.Before, checkpoint, turnID)
		}
	case "done":
		err = e.deliverLeadDone(ctx, task, repo, ws, plan.Before, startupPR, checkpoint, decision)
	}
	if errors.Is(err, errLeadDecisionNotClaimed) {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	settleErr := e.settleLeadAction(cleanupCtx, task, turnID, errors.Join(err, ctx.Err()))
	if errors.Is(err, errUndeliveredLeadInput) {
		err = nil
	}
	return errors.Join(err, settleErr)
}

func (e *Engine) settleLeadAction(ctx context.Context, task *store.Task, turnID int64, cause error) error {
	var current store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		var err error
		current, err = tx.Task(task.ID)
		if err != nil {
			return err
		}
		decision, err := tx.LeadDecision(task.ID, turnID)
		if err != nil {
			return err
		}
		if decision.Status != store.LeadDecisionPending && decision.Status != store.LeadDecisionStarted {
			return nil
		}
		interrupted := errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) || errors.Is(cause, ErrHotDetach)
		if decision.Status == store.LeadDecisionPending && interrupted {
			return nil
		}
		status, outcome := store.LeadDecisionCompleted, current.State
		switch {
		case current.PendingEffect != "":
			status, outcome = store.LeadDecisionUncertain, "pending_effect"
		case interrupted && current.State == store.Running:
			status, outcome = store.LeadDecisionUncertain, "interrupted"
		case errors.Is(cause, errUndeliveredLeadInput):
			status, outcome = store.LeadDecisionSuperseded, "new_input"
			if decision.Status == store.LeadDecisionStarted && decision.Action == "done" {
				plan, err := decodeLeadDecision(decision)
				if err != nil {
					return err
				}
				if plan.Verdict.GitHubEdits != nil {
					if _, err := tx.RetireUnsentLeadGitHubEdits(task.ID); err != nil {
						return err
					}
				}
			}
		case cause != nil:
			outcome = "failed"
		}
		return tx.MoveLeadDecision(task.ID, turnID, decision.Status, status, outcome)
	})
	if err == nil {
		*task = current
	}
	return err
}

// reconcileLeadAction keeps an interrupted claim from executing again. The
// existing pending-effect recovery owns external readback; a claim without a
// journal requires ordinary explicit recovery before Lead may plan again.
func (e *Engine) reconcileLeadAction(ctx context.Context, task *store.Task, journalSettled bool) error {
	decision, err := e.Store.UnsettledLeadDecision(ctx, task.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil || decision.Status == store.LeadDecisionPending {
		return err
	}
	if !journalSettled && task.State == store.Running && task.ReconcileAction != reconcile.Resume {
		return errors.New("interrupted Lead action has no confirmed outcome")
	}
	outcome := task.State
	if journalSettled {
		outcome = "effect_reconciled"
	} else if task.State == store.Running {
		outcome = "recovery_released"
	}
	return e.Store.Change(ctx, func(tx *store.Tx) error {
		return tx.MoveLeadDecision(task.ID, decision.TurnID, decision.Status, store.LeadDecisionCompleted, outcome)
	})
}
