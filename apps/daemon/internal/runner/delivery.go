package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (e *Engine) afterPush(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	actual, exists, err := e.GitHub.GetBranchSHA(ctx, repo, task.Branch)
	if err != nil {
		return err
	}
	if !exists || actual != head {
		return fmt.Errorf("GitHub did not confirm the pushed branch at the journaled HEAD")
	}
	if task.PRNumber > 0 {
		pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
		if err != nil {
			return err
		}
		return e.syncPRBody(ctx, task, repo, pr, head)
	}
	return e.createPR(ctx, task, repo, head)
}

func (e *Engine) syncPRBody(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest, head string) error {
	if !matchesTaskPR(task, repo, pr, head) || pr.State != "open" {
		return fmt.Errorf("PR identity does not match the pushed candidate")
	}
	if task.PRBody != "" && pr.Body != buildPRBody(task) {
		effectCtx, leave, err := e.beginEffect(ctx)
		if err != nil {
			return err
		}
		defer leave()
		ctx = effectCtx
		if err := e.update(ctx, task, func(t *store.Task) {
			t.PRNumber, t.PRURL = pr.Number, pr.URL
			t.PendingEffect = "update_pr_body:" + head
		}); err != nil {
			return err
		}
		if err := e.GitHub.UpdatePRBody(ctx, repo, pr.Number, buildPRBody(task)); err != nil {
			return err
		}
		pr, err = e.GitHub.GetPR(ctx, repo, pr.Number)
		if err != nil {
			return err
		}
	}
	return e.confirmPR(ctx, task, repo, pr, head)
}

func (e *Engine) createPR(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if err := e.update(ctx, task, func(t *store.Task) { t.PendingEffect = "create_pr:" + head }); err != nil {
		return err
	}
	pr, err := e.GitHub.CreatePR(ctx, repo, task.Branch, task.Title, buildPRBody(task))
	if err != nil {
		return err
	}
	return e.confirmPR(ctx, task, repo, pr, head)
}

func (e *Engine) confirmPR(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest, head string) error {
	if !matchesTaskPR(task, repo, pr, head) || pr.State != "open" {
		return fmt.Errorf("PR identity does not match the pushed candidate")
	}
	if task.PRBody != "" && pr.Body != buildPRBody(task) {
		return fmt.Errorf("GitHub did not confirm the delivered PR body")
	}
	return e.update(ctx, task, func(t *store.Task) {
		t.PRNumber, t.PRURL, t.PendingEffect, t.ReconcileAction = pr.Number, pr.URL, "", ""
		t.ApprovedSHA, t.ReviewedSHA, t.ReconcileReason = "", "", ""
		t.State = store.Reviewing
	})
}

func matchesTaskPR(task *store.Task, repo config.Repo, pr merge.PullRequest, head string) bool {
	return pr.Number > 0 && (task.PRNumber == 0 || task.PRNumber == pr.Number) && pr.URL != "" &&
		pr.HeadSHA == head && head != "" && pr.HeadBranch == task.Branch && pr.BaseBranch == repo.BaseBranch
}

func (e *Engine) recoverEffect(ctx context.Context, task *store.Task, repo config.Repo) error {
	if task.ReconcileAction != "resume" && task.ReconcileAction != "resolve_unmerged" {
		return fmt.Errorf("interrupted external operation requires explicit reconciliation")
	}
	kind, head, found := strings.Cut(task.PendingEffect, ":")
	if !found || head == "" {
		return fmt.Errorf("invalid durable operation identity")
	}
	switch kind {
	case "push":
		if task.State != store.Running {
			return store.ErrConflict
		}
		return e.recoverPush(ctx, task, repo, head)
	case "create_pr":
		if task.State != store.Running {
			return store.ErrConflict
		}
		pr, exists, err := e.GitHub.FindPR(ctx, repo, task.Branch)
		if err != nil {
			return err
		}
		if exists {
			if task.ReconcileAction == "resolve_unmerged" {
				return e.syncPRBody(ctx, task, repo, pr, head)
			}
			return e.confirmPR(ctx, task, repo, pr, head)
		}
		if task.ReconcileAction != "resolve_unmerged" {
			return fmt.Errorf("GitHub has no PR for the recorded branch; resolve the unmerged task to create it")
		}
		return e.afterPush(ctx, task, repo, head)
	case "update_pr_body":
		if task.State != store.Running || task.PRNumber <= 0 || task.PRBody == "" {
			return store.ErrConflict
		}
		pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
		if err != nil {
			return err
		}
		if task.ReconcileAction == "resolve_unmerged" {
			return e.syncPRBody(ctx, task, repo, pr, head)
		}
		return e.confirmPR(ctx, task, repo, pr, head)
	case "merge":
		if task.State != store.Merging || task.ReviewedSHA != head {
			return store.ErrConflict
		}
		pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
		if err != nil {
			return err
		}
		if !matchesTaskPR(task, repo, pr, head) {
			return fmt.Errorf("PR moved after the recorded merge operation")
		}
		if pr.State == "merged" {
			return e.confirmMerge(ctx, task, pr)
		}
		if pr.State != "open" || task.ReconcileAction != "resolve_unmerged" {
			return fmt.Errorf("GitHub did not confirm the recorded merge completed")
		}
		return e.merge(ctx, task, repo)
	default:
		return fmt.Errorf("unknown durable GitHub operation")
	}
}

func (e *Engine) recoverPush(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	got, exists, err := e.GitHub.GetBranchSHA(ctx, repo, task.Branch)
	if err != nil {
		return err
	}
	if exists && got == head {
		return e.afterPush(ctx, task, repo, head)
	}
	if task.ReconcileAction != "resolve_unmerged" {
		return fmt.Errorf("GitHub did not confirm the recorded push completed")
	}
	if exists {
		// After a rejected or manually reopened review ReviewedSHA is cleared.
		// The report still identifies the previous reviewed branch head.
		prior := task.ReviewedSHA
		if prior == "" && task.ReviewReport != "" {
			prior = storedReviewBaseline(task.ReviewReport)
		}
		if got != prior || task.PRNumber == 0 {
			return fmt.Errorf("a different commit now occupies the recorded branch")
		}
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		return err
	}
	if ws.Branch != task.Branch {
		return fmt.Errorf("local branch differs from the recorded operation")
	}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if err := e.Worktrees.PushSHA(ctx, repo, ws, head); err != nil {
		return err
	}
	return e.afterPush(ctx, task, repo, head)
}

func storedReviewBaseline(report string) string {
	// Recovery uses the previous commit identity from the archived report.
	// The report itself never authorizes a merge or a new approval.
	var evidence struct {
		Baseline string `json:"baseline"`
	}
	raw := strings.TrimSpace(report)
	if body, ok := strings.CutPrefix(raw, "```json\n"); ok {
		raw, ok = strings.CutSuffix(body, "\n```")
		if !ok {
			return ""
		}
	}
	if err := json.Unmarshal([]byte(raw), &evidence); err != nil {
		return ""
	}
	return evidence.Baseline
}

func (e *Engine) merge(ctx context.Context, task *store.Task, repo config.Repo) error {
	if task.ReviewedSHA == "" {
		return fmt.Errorf("merge requires an approved review at the exact HEAD")
	}
	if repo.MergePolicy == "manual" && task.ApprovedSHA == "" {
		return e.readyForApproval(ctx, task, nil)
	}
	if task.ApprovedSHA != "" && task.ApprovedSHA != task.ReviewedSHA {
		return fmt.Errorf("approval does not match the candidate reviewed HEAD")
	}
	interval, limit := e.CIPollInterval, e.CIWaitLimit
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if limit <= 0 {
		limit = 15 * time.Minute
	}
	waitCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		return err
	}
	if task.ReviewedBaseSHA == "" {
		// A live pre-existing merge approval without a frozen baseline came
		// from an old candidate. Do not authorize it by checking the latest
		// local HEAD: send it to a fresh review instead, clearing the
		// approved/reviewed HEAD while leaving the drift counter unchanged.
		if err := e.update(ctx, task, func(t *store.Task) {
			t.ApprovedSHA, t.ReviewedSHA = "", ""
			// Clear any stale merge intent and reconciliation bookkeeping so
			// the next phase cannot replay a journaled merge:<sha> from the
			// wrong (fresh-review) state.
			t.PendingEffect, t.ReconcileAction, t.ReconcileReason = "", "", ""
			// Return the re-review to the coding queue for admission.
			t.State, t.ResumeState = store.Queued, store.Reviewing
		}); err != nil {
			return err
		}
		return nil
	}
	parent, err := e.latestRun(ctx, task.ID, roleLead)
	if err != nil {
		return err
	}
	fetchBase := func(ctx context.Context) (string, error) {
		// Fresh Git read through the shared worktree; the guard runs this
		// under the (repo, base_branch) merge lock so a concurrent merge can
		// never advance the base between the check and the merge.
		return e.Worktrees.FetchBase(ctx, repo, ws)
	}
	for {
		var writer *runlog.Writer
		var leave func()
		pr, err := e.Guard.Merge(waitCtx, repo, task.PRNumber, task.ReviewedSHA, task.ReviewedBaseSHA, fetchBase, func() error {
			_, endEffect, err := e.beginEffect(waitCtx)
			if err != nil {
				return err
			}
			leave = endEffect
			record := store.Run{TaskID: task.ID, Role: roleMerge, Label: "guarded merge", Backend: "github"}
			if parent != nil {
				record.ParentRunID = &parent.ID
			}
			writer, err = runlog.Open(waitCtx, e.Store, e.LogRoot, *task, record, "")
			if err != nil {
				return err
			}
			return e.update(waitCtx, task, func(t *store.Task) { t.PendingEffect = "merge:" + t.ReviewedSHA })
		})
		if leave != nil {
			defer leave()
		}
		if writer != nil {
			record := writer.Run
			record.Summary = fmt.Sprintf("Merged PR #%d at %s", pr.Number, task.ReviewedSHA)
			if err := finishRun(waitCtx, writer, record, err); err != nil {
				return err
			}
		}
		if err == nil {
			return e.confirmMerge(ctx, task, pr)
		}
		var staleBase *merge.BaseBranchStaleError
		if errors.As(err, &staleBase) {
			// Typed drift was confirmed under the merge lock; route it back
			// to the Lead strictly outside the lock. An already-completed
			// merge returns success above and is never undone here.
			return e.classifyStaleBase(ctx, task, repo, ws, staleBase, task.ReviewedBaseSHA)
		}
		if !errors.Is(err, merge.ErrChecksPending) {
			if errors.Is(err, merge.ErrStaleReview) && task.PendingEffect == "" {
				if updateErr := e.update(ctx, task, func(t *store.Task) {
					t.ApprovedSHA, t.ReviewedSHA = "", ""
					// Return the re-review to the coding queue so it takes
					// its turn under the current node capacity and repo order.
					t.State, t.ResumeState = store.Queued, store.Reviewing
				}); updateErr != nil {
					return errors.Join(err, updateErr)
				}
				return nil
			}
			return err
		}
		timer := time.NewTimer(interval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return fmt.Errorf("required GitHub checks still pending: %w", waitCtx.Err())
		case <-timer.C:
		}
	}
}

func (e *Engine) confirmMerge(ctx context.Context, task *store.Task, pr merge.PullRequest) error {
	if pr.State != "merged" || pr.Number != task.PRNumber || pr.HeadSHA != task.ReviewedSHA ||
		pr.HeadBranch != task.Branch {
		return fmt.Errorf("GitHub did not confirm the reviewed PR was merged")
	}
	return e.finalizeMergedTask(ctx, task, pr)
}

// closeLeadActorTerminal closes a task's Lead actor and drops its mailbox
// inside the caller's terminal transition transaction. A missing actor is
// not an error; an already-closed actor is left untouched.
func closeLeadActorTerminal(tx *store.Tx, taskID string) error {
	lead, err := tx.Actor(taskID, store.LeadActorID(taskID))
	switch {
	case err == nil && lead.State != store.ActorClosed:
		lead.State = store.ActorClosed
		if err := tx.SaveActor(&lead); err != nil {
			return err
		}
		return tx.DropActorMessages(taskID, lead.ID)
	case err != nil && !errors.Is(err, store.ErrNotFound):
		return err
	}
	return nil
}

// finalizeMergedTask is confirmMerge's durable finalization transaction for a
// PR whose merge GitHub has already proven: it closes and drains the Lead
// actor, converges the task to merged and clears any stale journal and
// reconcile bookkeeping under an optimistic CAS on the task state. The
// reviewed merge guards above stay unchanged; callers on preflight or closure
// paths must have verified the merged PR identity (number, task branch,
// configured base) for their own path.
func (e *Engine) finalizeMergedTask(ctx context.Context, task *store.Task, pr merge.PullRequest) error {
	var merged store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != task.State {
			return store.ErrConflict
		}
		if err := closeLeadActorTerminal(tx, task.ID); err != nil {
			return err
		}
		current.State = store.Merged
		current.PRURL = pr.URL
		current.PendingEffect, current.ReconcileAction, current.ReconcileReason = "", "", ""
		// A confirmed merge is the definitive end of consecutive drift; later
		// branch advances never resurrect a merged task.
		current.BaseDriftRounds = 0
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		merged = current
		return nil
	})
	if err == nil {
		*task = merged
	}
	return err
}

func (e *Engine) readyForApproval(ctx context.Context, task *store.Task, update func(*store.Task)) error {
	return e.setAttention(ctx, task, store.ReadyToMerge, "ready_to_merge",
		"审查已通过，请确认是否合并 "+task.PRURL+"。", update)
}
