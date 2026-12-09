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
//     mailbox event queued for the existing Lead actor. Running/Reviewing
//     origins keep their coding slot and park directly as running, so the
//     existing Engine.Run loop re-enters the Lead. A Merging origin holds no
//     slot under the scheduler, so it parks as queued with
//     resume_state=running and is re-admitted under max_concurrent_tasks
//     like any coding task.
//   - at the cap: to needs_input with an Attention for human coordination.
//     The stale event also stays queued in the Lead mailbox so it coalesces
//     with the eventual human reply; needs_input blocks Lead delivery, and
//     the human reply re-queues the task for slot admission.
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
				summarizeExecutionError(repo.BaseBranch), current.BaseDriftRounds, shortSHA(latest), shortSHA(frozen))
		} else if current.State == store.Merging {
			// Put the Lead sync turn back in the coding queue so its
			// admission uses the current capacity and repo order.
			current.State, current.ResumeState = store.Queued, store.Running
		} else {
			current.State, current.ResumeState = store.Running, ""
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		if err := enqueueLeadReviewEvent(tx, current, repo, ws, store.MailboxBaseBranchStale, data); err != nil {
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

// enqueueLeadReviewEvent uses the controller's actor and session layout
// for legacy tasks that predate Lead actor bookkeeping.
func enqueueLeadReviewEvent(tx *store.Tx, task store.Task, repo config.Repo, ws Workspace, kind string, data []byte) error {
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
		return fmt.Errorf("runner: lead actor closed while a required %s event is pending; reconciliation required", kind)
	}
	_, err = tx.EnqueueActorMessage(store.ActorMessage{
		TaskID: task.ID, ToActorID: lead.ID, Kind: kind, Payload: data,
	})
	return err
}

// gateCandidateAncestry runs the shared candidate-ancestry gate (daemon.md
// §6.3) before any push, PR write or review hand-off: the candidate must
// contain the latest origin/<base_branch>. Queue repos own integration: the
// Git fetch still proves the target ref exists, but the pinned workspace
// base (the merge-base frozen at Lead preparation) is the review baseline
// and the queue builds the exact candidate onto the live base, so origin
// movement must not spin the Lead. On strict repos a candidate missing the
// latest base is routed to the Lead through handleBaseDrift; drifted is
// reported even when that transition errors, so callers stop either way.
func (e *Engine) gateCandidateAncestry(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace) (string, bool, error) {
	return e.gateCandidateAncestryAdmission(ctx, task, repo, ws, nil)
}

// gateCandidateAncestryAdmission is the shared gate with the strict Done-gate
// decision admission hook: when the candidate misses the latest base,
// admitDrift runs before handleBaseDrift accounts the round. The Done path
// passes the claimLeadDecision admission, whose accepted-decision checks and
// human-reply reset must land before the new drift is counted (a stale,
// rejected, superseded or ordinary automated sync decision never resets the
// budget); a nil hook keeps the plain shared-gate behavior for callers with
// no undecided Lead turn.
func (e *Engine) gateCandidateAncestryAdmission(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, admitDrift func() error) (string, bool, error) {
	latest, err := e.checkBase(ctx, repo, ws, "")
	if err != nil {
		return "", false, err
	}
	if repo.GitMergeQueue != nil {
		return ws.BaseSHA, false, nil
	}
	drifted, err := e.gateCandidateAtBaseAdmission(ctx, task, repo, ws, latest, admitDrift)
	return latest, drifted, err
}

func (e *Engine) gateCandidateAtBase(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, latest string,
) (bool, error) {
	return e.gateCandidateAtBaseAdmission(ctx, task, repo, ws, latest, nil)
}

func (e *Engine) gateCandidateAtBaseAdmission(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, latest string, admitDrift func() error,
) (bool, error) {
	contains, err := e.Worktrees.ContainsBase(ctx, ws, latest)
	if err != nil {
		return false, boundedPhaseCause(fmt.Errorf("check candidate ancestry: %w", err))
	}
	if contains {
		return false, nil
	}
	// Use the previously frozen baseline as stale evidence when present; on
	// a first Done it is empty, so fall back to the prepared base.
	stale := task.ReviewedBaseSHA
	if stale == "" {
		stale = ws.BaseSHA
	}
	// Done-gate admission ordering: the accepted decision is claimed —
	// authority, state and decision checks plus the human-reply budget
	// reset — strictly before the drift transition accounts the round.
	if admitDrift != nil {
		if err := admitDrift(); err != nil {
			return true, err
		}
	}
	return true, e.handleBaseDrift(ctx, task, repo, ws, stale, latest)
}

func (e *Engine) checkBase(ctx context.Context, repo config.Repo, ws Workspace, frozen string) (string, error) {
	return merge.CheckBase(ctx, frozen, func(ctx context.Context) (string, error) {
		base, err := e.Worktrees.FetchBase(ctx, repo, ws)
		if err != nil {
			return "", boundedPhaseCause(err)
		}
		return base, nil
	})
}

// gateFrozenBase applies the strict frozen-tip policy. The read may have
// a shorter deadline than the task context used for the durable handoff.
func (e *Engine) gateFrozenBase(readCtx, ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace, frozen string,
) error {
	if repo.GitMergeQueue != nil || frozen == "" {
		return nil
	}
	_, err := e.checkBase(readCtx, repo, ws, frozen)
	var drift *merge.BaseBranchStaleError
	if !errors.As(err, &drift) || errors.Is(err, merge.ErrFetchBase) {
		return err
	}
	if err := e.classifyStaleBase(ctx, task, repo, ws, drift, frozen); err != nil {
		return err
	}
	return baseDriftHandled
}

// reviewBaseline resolves the frozen baseline for a review round before any
// reviewer work runs. It returns the fresh base tip plus whether the round
// must detour into drift handling first. Legacy or orphan reviewing rows
// with an empty frozen baseline are backfilled only after verifying the
// candidate actually contains the current base; a stale candidate returns
// to the Lead instead of creating approvals without a baseline.
func (e *Engine) reviewBaseline(ctx context.Context, task *store.Task, repo config.Repo,
	ws Workspace) (string, bool, error) {
	if repo.GitMergeQueue != nil {
		// Queue freeze: the reviewed base is the pinned merge-base stored at
		// Done; a legacy row without one adopts the workspace base. The
		// queue owns live-base integration, so Git drift never detours
		// review here.
		if task.ReviewedBaseSHA != "" {
			return task.ReviewedBaseSHA, false, nil
		}
		if err := e.update(ctx, task, func(t *store.Task) { t.ReviewedBaseSHA = ws.BaseSHA }); err != nil {
			return "", false, err
		}
		return ws.BaseSHA, false, nil
	}
	frozen := task.ReviewedBaseSHA
	latest, err := e.checkBase(ctx, repo, ws, frozen)
	var drift *merge.BaseBranchStaleError
	if errors.As(err, &drift) && !errors.Is(err, merge.ErrFetchBase) {
		return latest, true, nil
	}
	if err != nil {
		return "", false, err
	}
	// Legacy Reviewing rows could have reached review without Done Gate
	// ancestry evidence, including rows with an already frozen base.
	contains, err := e.Worktrees.ContainsBase(ctx, ws, latest)
	if err != nil {
		return "", false, boundedPhaseCause(fmt.Errorf("check review candidate ancestry: %w", err))
	}
	if !contains {
		return latest, true, nil
	}
	if frozen == "" {
		if err := e.update(ctx, task, func(t *store.Task) { t.ReviewedBaseSHA = latest }); err != nil {
			return "", false, err
		}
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
