package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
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
		if task.State != store.Merging || task.ReviewedSHA != head || task.PRNumber <= 0 {
			return store.ErrConflict
		}
		pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
		if err != nil {
			return err
		}
		if pr.State == "merged" {
			return e.finalizeMerge(ctx, task, repo, pr)
		}
		if !matchesTaskPR(task, repo, pr, head) {
			return fmt.Errorf("PR moved after the recorded merge operation")
		}
		if pr.State != "open" || task.ReconcileAction != "resolve_unmerged" {
			return fmt.Errorf("GitHub did not confirm the recorded merge completed")
		}
		return e.merge(ctx, task, repo)
	case "close_issue":
		if task.ReconcileAction != "resume" || task.State != store.Merging ||
			task.ReviewedSHA != head || task.PRNumber <= 0 {
			return store.ErrConflict
		}
		pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
		if err != nil {
			return fmt.Errorf("verify merged PR before resuming issue closure: %w", err)
		}
		return e.finalizeMerge(ctx, task, repo, pr)
	case "verify_merge":
		// The known-merged marker is inspection-only: resume re-runs the proof
		// gate alone; a later open/moved/missing snapshot keeps the marker and
		// parks again (no merge replay, no Issue I/O). Only /resume (or the
		// valid /cancel) applies; resolve_unmerged is refused.
		if task.State != store.Merging || task.ReconcileAction != "resume" ||
			task.ReviewedSHA != head || task.PRNumber <= 0 {
			return store.ErrConflict
		}
		pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
		if err != nil {
			return fmt.Errorf("re-verify the recorded merged PR: %w", err)
		}
		if pr.State == "merged" && matchesTaskPR(task, repo, pr, head) {
			return e.finalizeMerge(ctx, task, repo, pr)
		}
		return fmt.Errorf("GitHub did not confirm the recorded merge completed for the reviewed PR. Merge-commit verification is still pending")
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
		effectCtx := ctx
		pr, err := e.Guard.Merge(waitCtx, repo, task.PRNumber, task.ReviewedSHA, task.ReviewedBaseSHA, fetchBase, func() error {
			if err := waitCtx.Err(); err != nil {
				return err
			}
			// Carry the same admission into issue closure, which may continue
			// after the merge guard releases its lock and its CI deadline.
			admitted, endEffect, err := e.beginEffect(ctx)
			if err != nil {
				return err
			}
			effectCtx = admitted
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
			// Only an acknowledged, confirmed readback may carry the
			// observed-merged summary — and even then it stays a snapshot, not
			// delivery success: the merge-commit proof and issue closure
			// verify afterwards. Failed guards keep finishRun's own report.
			if err == nil {
				record.Summary = fmt.Sprintf("PR #%d readback observed merged; delivery verification pending", pr.Number)
			}
			if finishErr := finishRun(effectCtx, writer, record, err); finishErr != nil {
				return finishErr
			}
		}
		if err == nil {
			return e.finalizeMerge(effectCtx, task, repo, pr)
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

func (e *Engine) finalizeMerge(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest) error {
	if pr.State != "merged" || task.PRNumber <= 0 || task.Branch == "" || repo.BaseBranch == "" ||
		!matchesTaskPR(task, repo, pr, task.ReviewedSHA) {
		return fmt.Errorf("GitHub did not confirm the reviewed PR was merged")
	}
	// The proof and its failure journaling run inside the hot-exit effect
	// barrier: once admitted, a detach waits for the verification outcome and
	// no journal write can escape it.
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	// Durable marker before the proof read: the merged identity was just
	// observed, so the row switches to inspection-only verification before
	// any evidence is fetched and no later admission can replay the merge.
	if err := e.persistVerifyMerge(ctx, task); err != nil {
		return fmt.Errorf("record merge verification phase: %w", err)
	}
	if err := e.proveMergedCommit(ctx, task, repo, pr); err != nil {
		// The verify_merge marker is already durable, so reconciliation can
		// only resume the proof (or cancel): no re-merge, no Issue I/O.
		return fmt.Errorf("merge proof: %w", err)
	}
	// Staleness gate before the first Issue GET: the persisted row must still
	// describe the exact operation this engine just proved, or another
	// admission owns the task and this instance must not touch the issue.
	current, err := e.Store.Task(ctx, task.ID)
	if err != nil {
		return fmt.Errorf("re-read the merging task before source issue closure: %w", err)
	}
	if !sameMergeOperation(&current, task) {
		return fmt.Errorf("%w: the merging operation changed during delivery verification", store.ErrConflict)
	}
	state, err := e.sourceIssueState(ctx, task, repo)
	if err != nil {
		inspectErr := fmt.Errorf("inspect source issue before closure: %w", err)
		// The PR is already merged. Record the recovery phase even though
		// inspection failed before any PATCH could be attempted.
		if recordErr := e.recordIssueClosure(ctx, task); recordErr != nil {
			return fmt.Errorf("%w (record source issue closure phase: %w)", inspectErr, recordErr)
		}
		return inspectErr
	}
	if state == "open" {
		if err := e.recordIssueClosure(ctx, task); err != nil {
			return fmt.Errorf("record source issue closure intent: %w", err)
		}
		if err := e.GitHub.CloseIssue(ctx, repo, task.IssueNumber); err != nil {
			return fmt.Errorf("close source issue after PR merge: %w", err)
		}
		state, err = e.sourceIssueState(ctx, task, repo)
		if err != nil {
			return fmt.Errorf("read back source issue after closure: %w", err)
		}
		if state != "closed" {
			return fmt.Errorf("read back source issue after closure: GitHub did not confirm it closed")
		}
	}
	if err := e.confirmMerge(ctx, task, pr); err != nil {
		return fmt.Errorf("record merge and source issue closure: %w", err)
	}
	return nil
}

// proveMergedCommit is the one merge-proof gate in front of all finalization
// side effects. It requires the PR's reported MergeCommitOID to be a full
// 40-hex Git OID (validated before any transport call), to resolve via the
// phase-local repo-scoped exact commit GET to the very same commit, and that
// commit to carry the frozen reviewed base and head as its first and second
// parent in order. Squash (one parent) and octopus (more than two) shapes are
// explicitly unsupported. Error text never echoes remote SHA strings; the
// identity and ordered-parent policy lives here, wire integrity in the
// transport. An empty frozen base or head fails closed.
func (e *Engine) proveMergedCommit(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest) error {
	if !merge.ValidCommitOID(pr.MergeCommitOID) {
		return fmt.Errorf("GitHub did not report a valid merged commit for PR #%d", task.PRNumber)
	}
	if task.ReviewedSHA == "" || task.ReviewedBaseSHA == "" {
		return fmt.Errorf("delivery proof requires the frozen reviewed base and head")
	}
	commit, err := e.GitHub.GetCommit(ctx, repo, pr.MergeCommitOID)
	if err != nil {
		return fmt.Errorf("read the reported merged commit: %w", err)
	}
	if commit.SHA != pr.MergeCommitOID {
		return fmt.Errorf("the fetched commit does not match the PR's reported merged commit")
	}
	if len(commit.Parents) != 2 {
		return fmt.Errorf("unsupported post-merge shape: the merged commit has %d parents, want exactly [reviewed base, reviewed head]", len(commit.Parents))
	}
	if commit.Parents[0] != task.ReviewedBaseSHA || commit.Parents[1] != task.ReviewedSHA {
		return fmt.Errorf("the merged commit parents do not match the frozen reviewed base and head in order")
	}
	return nil
}

// persistVerifyMerge durably switches the row to the known-merged
// verify_merge:<sha> intent after finalizeMerge validated the merged PR
// identity (inside beginEffect, before the proof GET). The sameMergeOperation
// compare-and-set accepts an empty or matching merge:<sha> intent — dropping
// any stale resolve_unmerged authorization with it — and preserves
// close_issue:<sha> or an existing marker untouched; anything else fails
// closed.
func (e *Engine) persistVerifyMerge(ctx context.Context, task *store.Task) error {
	updated, err := e.Store.UpdateTask(ctx, task.ID, store.Merging, func(current *store.Task) error {
		if !sameMergeOperation(current, task) {
			return store.ErrConflict
		}
		switch current.PendingEffect {
		case "", "merge:" + task.ReviewedSHA:
			current.PendingEffect, current.ReconcileAction = "verify_merge:"+task.ReviewedSHA, ""
		case "verify_merge:" + task.ReviewedSHA:
			current.ReconcileAction = ""
		case "close_issue:" + task.ReviewedSHA:
		default:
			return store.ErrConflict
		}
		return nil
	})
	if err == nil {
		*task = updated
	}
	return err
}

// sameMergeOperation pins the exact reviewed delivery this engine instance
// is finalizing: merging state, journaled intent, reconciliation mode, frozen
// candidate and base, PR, branch, repo and issue identity. The frozen
// ReviewedBaseSHA is part of the transaction identity so a task re-based
// after a drift can never be finalized against another baseline's evidence.
func sameMergeOperation(current, expected *store.Task) bool {
	return current.State == store.Merging && current.PendingEffect == expected.PendingEffect &&
		current.ReconcileAction == expected.ReconcileAction && current.ReviewedSHA == expected.ReviewedSHA &&
		current.ReviewedBaseSHA == expected.ReviewedBaseSHA &&
		current.PRNumber == expected.PRNumber && current.Branch == expected.Branch &&
		current.Repo == expected.Repo && current.IssueNumber == expected.IssueNumber
}

func (e *Engine) recordIssueClosure(ctx context.Context, task *store.Task) error {
	updated, err := e.Store.UpdateTask(ctx, task.ID, store.Merging, func(current *store.Task) error {
		if !sameMergeOperation(current, task) {
			return store.ErrConflict
		}
		current.PendingEffect, current.ReconcileAction = "close_issue:"+task.ReviewedSHA, ""
		return nil
	})
	if err == nil {
		*task = updated
	}
	return err
}

func (e *Engine) sourceIssueState(ctx context.Context, task *store.Task, repo config.Repo) (string, error) {
	if task.IssueNumber <= 0 || repo.Repo == "" || !strings.EqualFold(task.Repo, repo.Repo) {
		return "", fmt.Errorf("invalid source issue identity")
	}
	issue, err := e.GitHub.GetIssue(ctx, repo, strconv.Itoa(task.IssueNumber))
	if err != nil {
		return "", err
	}
	if issue.Number != task.IssueNumber || !strings.EqualFold(issue.Repo, task.Repo) || issue.IsPullRequest {
		return "", fmt.Errorf("GitHub returned a different source issue or a pull request")
	}
	if issue.State != "open" && issue.State != "closed" {
		return "", fmt.Errorf("GitHub returned an unknown issue state")
	}
	return issue.State, nil
}

func (e *Engine) confirmMerge(ctx context.Context, task *store.Task, pr merge.PullRequest) error {
	var merged store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameMergeOperation(&current, task) {
			return store.ErrConflict
		}
		lead, err := tx.Actor(task.ID, store.LeadActorID(task.ID))
		switch {
		case err == nil && lead.State != store.ActorClosed:
			lead.State = store.ActorClosed
			if err := tx.SaveActor(&lead); err != nil {
				return err
			}
			if err := tx.DropActorMessages(task.ID, lead.ID); err != nil {
				return err
			}
		case err != nil && !errors.Is(err, store.ErrNotFound):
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
