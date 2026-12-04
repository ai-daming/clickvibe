package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (e *Engine) afterPush(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	if task.PRNumber == 0 {
		return e.createPR(ctx, task, repo, head)
	}
	if err := e.confirmPushedBranch(ctx, task, repo, head); err != nil {
		return err
	}
	pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return err
	}
	return e.syncPRBody(ctx, task, repo, pr, head)
}

func (e *Engine) syncPRBody(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest, head string) error {
	if !matchesTaskPR(task, repo, pr, head) || pr.State != "open" {
		return fmt.Errorf("PR identity does not match the pushed candidate")
	}
	if task.PRBody == "" || deliveredBodyMatches(pr.Body, buildPRBody(task)) {
		return e.confirmPR(ctx, task, repo, pr, head)
	}
	if task.ReconcileAction != "" && task.PRNumber == 0 {
		// FindPR recovered the create outcome. Keep that identity if the
		// pending delivery has to go back to the Lead for a base sync.
		if err := e.update(ctx, task, func(t *store.Task) {
			t.PRNumber, t.PRURL = pr.Number, pr.URL
		}); err != nil {
			return err
		}
	}
	if proceed, err := e.checkDeliveryReplayBase(ctx, task, repo, head); !proceed {
		return err
	}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if err := e.update(ctx, task, func(t *store.Task) {
		t.PRNumber, t.PRURL = pr.Number, pr.URL
		t.PendingEffect = "update_pr_body:" + head
	}); err != nil {
		return err
	}
	return e.updatePRBody(ctx, task, repo, head)
}

func (e *Engine) updatePRBody(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	body := buildPRBody(task)
	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		writeErr := e.GitHub.UpdatePRBody(ctx, repo, task.PRNumber, body)
		if err := ctx.Err(); err != nil {
			return err
		}
		if writeErr != nil && !github.IsTransientPRBodyUpdate(writeErr) {
			return writeErr
		}
		if writeErr != nil && attempt < maxAttempts {
			timer := time.NewTimer(time.Duration(attempt) * 100 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}

		// The previous write may have landed. A matching, open PR is the
		// evidence required to either confirm delivery or replay the write.
		pr, readErr := e.GitHub.GetPR(ctx, repo, task.PRNumber)
		if err := ctx.Err(); err != nil {
			return err
		}
		if writeErr == nil {
			if readErr != nil {
				return readErr
			}
			return e.confirmPR(ctx, task, repo, pr, head)
		}
		if readErr != nil {
			return fmt.Errorf("could not reconcile the PR body update: %w (PR read failed: %v)", writeErr, readErr)
		}
		if !matchesTaskPR(task, repo, pr, head) || pr.State != "open" {
			return fmt.Errorf("could not reconcile the PR body update: %w (PR identity or open state changed)", writeErr)
		}
		if deliveredBodyMatches(pr.Body, body) {
			return e.confirmPR(ctx, task, repo, pr, head)
		}
		if attempt == maxAttempts {
			return writeErr
		}
	}
}

func (e *Engine) createPR(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	pr, exists, err := e.GitHub.FindPR(ctx, repo, task.Branch)
	if err != nil {
		return err
	}
	if exists {
		return e.syncPRBody(ctx, task, repo, pr, head)
	}
	if task.PRNumber != 0 {
		return fmt.Errorf("GitHub did not find the recorded PR for the branch")
	}
	if task.ReconcileAction != "" {
		// A missing PR alone does not justify retiring the stale intent if
		// the task branch moved. Verify its identity before any drift handoff.
		if err := e.confirmPushedBranch(ctx, task, repo, head); err != nil {
			return err
		}
		if proceed, err := e.checkDeliveryReplayBase(ctx, task, repo, head); !proceed {
			return err
		}
	}
	if err := e.confirmPushedBranch(ctx, task, repo, head); err != nil {
		return err
	}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if err := e.update(ctx, task, func(t *store.Task) { t.PendingEffect = "create_pr:" + head }); err != nil {
		return err
	}
	pr, err = e.GitHub.CreatePR(ctx, repo, task.Branch, task.Title, buildPRBody(task))
	if err != nil {
		return err
	}
	return e.confirmPR(ctx, task, repo, pr, head)
}

func (e *Engine) confirmPushedBranch(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	actual, exists, err := e.GitHub.GetBranchSHA(ctx, repo, task.Branch)
	if err != nil {
		return err
	}
	if !exists || actual != head {
		return fmt.Errorf("GitHub did not confirm the pushed branch at the journaled HEAD")
	}
	return nil
}

func deliveredBodyMatches(actual, expected string) bool {
	return strings.TrimSpace(strings.ReplaceAll(actual, "\r\n", "\n")) ==
		strings.TrimSpace(strings.ReplaceAll(expected, "\r\n", "\n"))
}

func (e *Engine) confirmPR(ctx context.Context, task *store.Task, repo config.Repo, pr merge.PullRequest, head string) error {
	if !matchesTaskPR(task, repo, pr, head) || pr.State != "open" {
		return fmt.Errorf("PR identity does not match the pushed candidate")
	}
	if task.PRBody != "" && !deliveredBodyMatches(pr.Body, buildPRBody(task)) {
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
		return e.createPR(ctx, task, repo, head)
	case "update_pr_body":
		if task.State != store.Running || task.PRNumber <= 0 || task.PRBody == "" {
			return store.ErrConflict
		}
		pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
		if err != nil {
			return err
		}
		return e.syncPRBody(ctx, task, repo, pr, head)
	case "merge":
		if task.State != store.Merging || task.PRNumber <= 0 || task.ReviewedSHA != head {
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
		if pr.State != "open" {
			return fmt.Errorf("GitHub did not confirm the recorded merge completed")
		}
		if task.ReconcileAction != "resolve_unmerged" {
			return fmt.Errorf("the matching PR is still open on GitHub. After verifying the merge did not land, reply with /retry-merge to try again")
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
	if proceed, err := e.checkDeliveryBase(ctx, task, repo, ws, head); !proceed {
		return err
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

// A landed effect can be confirmed from GitHub alone. Before a resumed
// delivery performs a new write, apply the Done gate to the journaled HEAD.
// A false result without an error means the Lead owns the next step.
func (e *Engine) checkDeliveryReplayBase(ctx context.Context, task *store.Task, repo config.Repo, head string) (bool, error) {
	if task.ReconcileAction == "" {
		return true, nil
	}
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber)
	if err != nil {
		return false, err
	}
	return e.checkDeliveryBase(ctx, task, repo, ws, head)
}

func (e *Engine) checkDeliveryBase(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace, head string) (bool, error) {
	if ws.Branch != task.Branch {
		return false, fmt.Errorf("local branch differs from the recorded operation")
	}
	current, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return false, err
	}
	if current != head {
		return false, fmt.Errorf("local HEAD differs from the recorded operation")
	}
	base, err := e.Worktrees.FetchBase(ctx, repo, ws)
	if err != nil {
		return false, err
	}
	contains, err := e.Worktrees.ContainsBase(ctx, ws, base)
	if err != nil {
		return false, err
	}
	if !contains {
		// The caller confirmed that the write is still needed. Atomically
		// retire its obsolete intent and send the verified drift to the Lead.
		frozen := task.ReviewedBaseSHA
		if frozen == "" {
			frozen = ws.BaseSHA
		}
		if err := e.handleBaseDrift(ctx, task, repo, ws, frozen, base); err != nil {
			return false, fmt.Errorf("could not return the stale candidate to the Lead: %w", err)
		}
		return false, nil
	}
	return true, nil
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
	var merged store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != task.State {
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
