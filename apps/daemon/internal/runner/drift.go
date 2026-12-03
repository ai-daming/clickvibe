package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// baseDriftHandled signals that a helper already routed the task back to the
// Lead through handleBaseDrift; the phase caller must stop without turning
// the situation into a generic reconcile failure.
var baseDriftHandled = errors.New("runner: base drift handled; task returned to Lead")

// baseDriftEvent is the structured mailbox payload delivered to the Lead
// when a strict baseline gate detects that origin/<base_branch> advanced
// past the frozen review baseline (daemon.md §6.3–6.4, actor-orchestration
// §5.2 A and §10.9).
type baseDriftEvent struct {
	Repo       string `json:"repo"`
	BaseBranch string `json:"base_branch"`
	LatestSHA  string `json:"latest_sha"`
	FrozenSHA  string `json:"frozen_sha,omitempty"`
	Summary    string `json:"summary"`
}

// maxBaseDriftRounds is the consecutive strict-baseline drift cap
// (daemon.md §6.3): three consecutive drifts pause the task for human
// coordination instead of re-entering the sync loop. The cap is deliberately
// independent of max_review_rounds, which only limits reviewer rework.
const maxBaseDriftRounds = 3

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// handleBaseDrift records one consecutive strict-baseline drift round in a
// single store transaction and returns the task to the Lead for a sync.
//
// The transition is atomic: it bumps base_drift_rounds (without consuming a
// review round), clears the frozen review metadata and any stale pending
// effect or reconcile bookkeeping — the remote base is confirmed open past
// the baseline, so approvals and journaled intents for the frozen candidate
// can no longer be used — and routes the task:
//
//   - below the cap: back to the Lead with a durable base_branch_stale
//     mailbox event queued for the existing Lead actor. A transition
//     originating in Running or Reviewing still holds a coding slot and
//     parks directly as running, so the existing Engine.Run loop re-enters
//     the Lead and delivers the event. A transition originating in Merging
//     holds no coding slot under the scheduler: parking directly as running
//     would re-enter the heavy Lead without any capacity check, so it parks
//     as queued with resume_state=running instead. Engine.Run then exits on
//     the non-active queued state and the scheduler re-admits the sync turn
//     under max_concurrent_tasks like any coding task.
//   - at the cap: to needs_input with an Attention for human coordination.
//     The stale event also stays queued in the Lead mailbox so it coalesces
//     with the eventual human reply; needs_input blocks Lead delivery, so
//     nothing wakes the Lead until a human answers, and the human reply
//     re-queues the task for slot admission.
//
// The counter is only reset by a confirmed merge (confirmMerge) or by human
// recovery (HITL), never by a successful sync alone, so repeated base
// advances cannot livelock the review loop.
func (e *Engine) handleBaseDrift(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, frozen, latest string) error {
	cap := maxBaseDriftRounds
	var updated store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		// Concurrent valid HITL steering during Reviewing/Running bumps the
		// revision without changing the candidate, so raw revision inequality
		// must not reject here. Compare only the material review context that
		// the drift transition protects; the fresh row is updated in place,
		// preserving any mutable steering fields.
		if current.State != task.State || current.ReviewedSHA != task.ReviewedSHA ||
			current.ReviewedBaseSHA != task.ReviewedBaseSHA || current.PendingEffect != task.PendingEffect {
			return store.ErrConflict
		}
		current.BaseDriftRounds++
		current.ReviewedSHA, current.ApprovedSHA, current.ReviewedBaseSHA = "", "", ""
		current.PendingEffect, current.ReconcileReason, current.ReconcileAction = "", "", ""
		event := baseDriftEvent{
			Repo:       repo.Repo,
			BaseBranch: repo.BaseBranch,
			LatestSHA:  latest,
			FrozenSHA:  frozen,
			Summary: fmt.Sprintf("Origin %s advanced past the frozen baseline (%s -> %s); sync the main worktree with the latest base, resolve conflicts, re-verify, then report done again. Sync rounds do not consume review rounds (drift round %d of %d).",
				repo.BaseBranch, shortSHA(frozen), shortSHA(latest), current.BaseDriftRounds, cap),
		}
		attention := ""
		if current.BaseDriftRounds >= cap {
			current.State, current.ResumeState = store.NeedsInput, store.Running
			attention = fmt.Sprintf("基线分支 %s 已连续 %d 轮在同步后仍继续推进，为避免无限重审已暂停任务。当前远端基线 %s，此前冻结基线 %s。请人工协调基线推进策略；回复后 Lead 会结合答复将任务分支同步到最新基线并重走独立审查。",
				repo.BaseBranch, current.BaseDriftRounds, shortSHA(latest), shortSHA(frozen))
		} else if current.State == store.Merging {
			// A Merging row holds no coding slot under the scheduler: parking
			// directly as running would bypass max_concurrent_tasks for the
			// heavy Lead sync turn. Queue for capacity-gated re-admission
			// instead; the queued base_branch_stale mailbox event is delivered
			// when the scheduler lets the Lead back in.
			current.State, current.ResumeState = store.Queued, store.Running
		} else {
			current.State, current.ResumeState = store.Running, ""
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if err := enqueueLeadBaseDrift(tx, current, repo, ws, event); err != nil {
			return err
		}
		if attention != "" {
			if err := tx.NewAttention(current, store.NeedsInput, attention); err != nil {
				return err
			}
		}
		updated = current
		return nil
	})
	if err == nil {
		*task = updated
	}
	return err
}

// enqueueLeadBaseDrift queues the stale event for the Lead actor inside the
// same transaction as the drift transition. Legacy v3-era rows can predate
// actor bookkeeping, so a missing Lead is created here with the same identity
// and session layout the controller uses; a fresh Lead is then woken with the
// exact stale-base event instead of silently skipping the required sync.
// An unexpectedly closed Lead has no verified reopening route, so the
// transition fails safely and leaves reconciliation to the recovery path.
func enqueueLeadBaseDrift(tx *store.Tx, task store.Task, repo config.Repo, ws Workspace, event baseDriftEvent) error {
	lead, err := tx.Actor(task.ID, store.LeadActorID(task.ID))
	switch {
	case errors.Is(err, store.ErrNotFound):
		sessionDir := filepath.Join(filepath.Dir(ws.Dir), ".lead-sessions", fmt.Sprint(task.IssueNumber))
		actor := newLeadActor(task.ID, repo, sessionDir, ws)
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		lead = actor
	case err != nil:
		return err
	case lead.State == store.ActorClosed:
		return fmt.Errorf("runner: lead actor closed while a required base_branch_stale event is pending; reconciliation required")
	}
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	_, err = tx.EnqueueActorMessage(store.ActorMessage{
		TaskID: task.ID, ToActorID: lead.ID, Kind: store.MailboxBaseBranchStale, Payload: data,
	})
	return err
}

// confirmBaseDrift fetches the authoritative origin base tip and reports
// whether it moved past the frozen baseline. Git is authoritative: a failed
// or ambiguous fetch is an error, never an inferred drift.
func (e *Engine) confirmBaseDrift(ctx context.Context, repo config.Repo,
	ws Workspace, frozen string) (string, bool, error) {
	latest, err := e.Worktrees.FetchBase(ctx, repo, ws)
	if err != nil {
		return "", false, err
	}
	if latest == frozen {
		return latest, false, nil
	}
	return latest, true, nil
}

// reviewBaseline resolves the frozen baseline for a review round before any
// reviewer work runs. It returns the fresh base tip plus whether the round
// must detour into drift handling first. Legacy or orphan reviewing rows
// with an empty frozen baseline are backfilled only after verifying the
// candidate actually contains the current base; a stale candidate returns
// to the Lead instead of creating approvals without a baseline.
func (e *Engine) reviewBaseline(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace) (string, bool, error) {
	latest, err := e.Worktrees.FetchBase(ctx, repo, ws)
	if err != nil {
		return "", false, err
	}
	if task.ReviewedBaseSHA == "" {
		contains, err := e.Worktrees.ContainsBase(ctx, ws, latest)
		if err != nil {
			return "", false, err
		}
		if !contains {
			return latest, true, nil
		}
		if err := e.update(ctx, task, func(t *store.Task) { t.ReviewedBaseSHA = latest }); err != nil {
			return "", false, err
		}
		return latest, false, nil
	}
	if latest != task.ReviewedBaseSHA {
		return latest, true, nil
	}
	// An old Reviewing row may carry a ReviewedBaseSHA frozen before the Done
	// Gate existed. Git already confirmed the base tip matches, so verify the
	// exact candidate actually contains that baseline; a stale candidate
	// routes to drift instead of reviewing (or later approving) without it.
	contains, err := e.Worktrees.ContainsBase(ctx, ws, task.ReviewedBaseSHA)
	if err != nil {
		return "", false, err
	}
	if !contains {
		return latest, true, nil
	}
	return latest, false, nil
}

// classifyStaleBase turns a guard-reported typed drift into the shared
// drift transition. The merge lock was already released, so the routing
// happens strictly outside it.
func (e *Engine) classifyStaleBase(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, stale *merge.BaseBranchStaleError, frozen string) error {
	if stale == nil || stale.CurrentSHA == "" {
		return fmt.Errorf("merge guard reported base drift without the current base SHA")
	}
	return e.handleBaseDrift(ctx, task, repo, ws, frozen, stale.CurrentSHA)
}
