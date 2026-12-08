package runner

import (
	"context"
	"errors"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Attention external-ref keys of the store's ready_to_merge attention. The
// store keeps the ref names unexported; these literals mirror the stable
// typed contract and are only read through validated accessors below.
const (
	refProtectedBranch = "protected_branch"
)

// routeLeadAnswer applies a Lead "answer" verdict inside the turn-finish
// transaction. It restores the phase evidence the answered request captured
// without repeating review work or merging:
//   - an answer to a ready_to_merge approval request restores ReadyToMerge
//     with the same validated evidence (protected paths and protected-branch
//     refs) carried by a fresh attention of the same kind;
//   - an answer in an active Reviewing round with a prior approval re-enters
//     Reviewing so the existing completed-review path delivers without a
//     repeat review;
//   - an answer whose origin was a WAIT review or a needs_input pause
//     restores the original needs_input blocker with its resume stage;
//   - a generic Running question needs no phase change and keeps the task
//     running (the controller nudges the Lead to continue).
//
// An unread human reply racing this verdict means the Lead has not seen the
// newest input yet, so no approval evidence is ever restored around it.
func (e *Engine) routeLeadAnswer(tx *store.Tx, origin store.Task, _ leadResult) error {
	task, err := tx.Task(origin.ID)
	if err != nil {
		return err
	}
	if task.State != store.Running {
		return store.ErrConflict
	}
	if pending, err := tx.HasPendingLeadReply(task.ID); err != nil {
		return err
	} else if pending {
		// An unread reply raced this verdict: the Lead has not seen the newest
		// human input, so no phase or approval evidence is restored around it.
		// The pending mailbox wakes the Lead again.
		return nil
	}
	reply, err := tx.LastDeliveredLeadReply(task.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if reply.Phase == store.ReadyToMerge {
		return restoreReadyToMerge(tx, &task, reply.AttentionID)
	}
	if reply.Phase == store.NeedsInput && reply.AttentionID != nil {
		previous, err := tx.LatestAttention(task.ID)
		if err != nil {
			return err
		}
		if previous.ID != *reply.AttentionID || previous.Kind != store.NeedsInput || previous.Status != "resolved" {
			return store.ErrConflict
		}
		resume := reply.ResumePhase
		if resume == "" {
			resume = store.Running
		}
		return restoreReplyPause(tx, &task, resume, previous.Prompt)
	}
	if task.ResumeState != store.Reviewing && reply.Phase != store.Reviewing {
		// A reply during ordinary development leaves the Lead in control.
		return nil
	}
	if reviewPriorApproved(task) || task.ReviewReport == "" {
		// An already accepted approval is reused, and a review that had
		// not started is free to start once the question is answered.
		task.State, task.ResumeState = store.Reviewing, ""
		return tx.SaveTask(&task)
	}
	if prompt := waitBlockerSummary(task.ReviewReport); prompt != "" {
		return restoreReplyPause(tx, &task, store.Reviewing, prompt)
	}
	// A completed non-approval that needs rework leaves the Lead running.
	return nil
}

func restoreReplyPause(tx *store.Tx, task *store.Task, resume, prompt string) error {
	task.State, task.ResumeState = store.NeedsInput, resume
	if err := tx.SaveTask(task); err != nil {
		return err
	}
	return tx.NewAttention(*task, store.NeedsInput, prompt)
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

// restoreReadyToMerge restores the ReadyToMerge state with a fresh
// ready_to_merge attention carrying the same validated evidence (protected
// paths and protected-branch refs) as the acknowledged approval request.
// The validated candidate evidence itself — ReviewedSHA and PRBody — stays
// untouched, and nothing is merged here.
func restoreReadyToMerge(tx *store.Tx, task *store.Task, acked *int64) error {
	attention, err := tx.LatestAttention(task.ID)
	if err != nil {
		return err
	}
	if attention.Kind != store.AttentionReadyToMerge || acked == nil || attention.ID != *acked || attention.Status != "resolved" || task.ReviewedSHA == "" {
		return store.ErrConflict
	}
	task.State, task.ResumeState = store.ReadyToMerge, ""
	if err := tx.SaveTask(task); err != nil {
		return err
	}
	prompt := attention.Prompt
	if paths := attention.ProtectedPaths(); len(paths) > 0 {
		return tx.NewProtectedPathsAttention(*task, prompt, paths)
	}
	if branch := attention.ExternalRefs[refProtectedBranch]; branch != "" {
		return tx.NewProtectedBranchAttention(*task, prompt, branch)
	}
	return tx.NewAttention(*task, store.AttentionReadyToMerge, prompt)
}

// waitBlockerSummary derives a bounded, safe blocker text from a recorded
// review report: the WAIT decision brief when the report parses as a WAIT
// verdict, an empty string otherwise.
func waitBlockerSummary(report string) string {
	verdict, err := review.Parse(report)
	if err != nil || verdict == nil || verdict.Decision != review.Wait {
		return ""
	}
	return safeAttentionReport(verdict.DecisionBrief)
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
	if pr.HeadSHA != head {
		return fmt.Errorf("explicit review refused: recorded PR #%d head %s does not match the Lead worktree HEAD %s",
			task.PRNumber, shortSHA(pr.HeadSHA), shortSHA(head))
	}
	latest := ws.BaseSHA
	if repo.GitMergeQueue == nil {
		fetched, err := e.Worktrees.FetchBase(ctx, repo, ws)
		if err != nil {
			return err
		}
		contains, err := e.Worktrees.ContainsBase(ctx, ws, fetched)
		if err != nil {
			return err
		}
		if !contains {
			// Use the previously frozen baseline as stale evidence when
			// present; on a first explicit review it is empty.
			stale := task.ReviewedBaseSHA
			if stale == "" {
				stale = ws.BaseSHA
			}
			return e.handleBaseDrift(ctx, task, repo, ws, stale, fetched)
		}
		latest = fetched
	}
	err = e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Running || current.PendingEffect != "" {
			return store.ErrConflict
		}
		pending, err := tx.HasPendingLeadReply(task.ID)
		if err != nil {
			return err
		}
		if pending {
			// Leave the task running so the engine dispatches the new reply
			// to Lead, rather than treating an ordinary race as a failure.
			return nil
		}
		if current.Revision != task.Revision {
			return store.ErrConflict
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
