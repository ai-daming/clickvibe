package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type checkWaitWorktrees struct {
	WorktreeManager
	latest   string
	err      error
	fetches  int
	deadline time.Time
}

func (w *checkWaitWorktrees) FetchBase(ctx context.Context, _ config.Repo, _ Workspace) (string, error) {
	w.fetches++
	w.deadline, _ = ctx.Deadline()
	return w.latest, w.err
}

func TestWaitForChecksStrictBaseline(t *testing.T) {
	const advancedBase = "3333333333333333333333333333333333333333"
	const eligibilityError = "the PR is no longer eligible for review or merge"
	fetchCause := errors.New("connection reset by peer")
	fetchErr := fmt.Errorf("runner: fetch base branch: %w", fetchCause)
	for _, tc := range []struct {
		name                                string
		conflict, draft, mismatch, unfrozen bool
		latest                              string
		fetchErr                            error
		wantFetches                         int
		wantErr                             error
		wantMessage                         string
	}{
		{name: "conflict with stale aligned snapshot", conflict: true, latest: advancedBase, wantFetches: 1, wantErr: baseDriftHandled},
		{name: "conflict and mismatch share a fetch", conflict: true, mismatch: true, latest: advancedBase, wantFetches: 1, wantErr: baseDriftHandled},
		{name: "snapshot mismatch alone detects drift", mismatch: true, latest: advancedBase, wantFetches: 1, wantErr: baseDriftHandled},
		{name: "snapshot mismatch without drift", mismatch: true, wantFetches: 1, wantErr: merge.ErrStaleReview},
		{name: "conflict_and_mismatch_without_drift", conflict: true, mismatch: true, wantFetches: 1, wantMessage: eligibilityError},
		{name: "conflict on current base", conflict: true, wantFetches: 1, wantMessage: eligibilityError},
		{name: "draft", draft: true, wantMessage: eligibilityError},
		{name: "draft with mismatch", draft: true, conflict: true, mismatch: true, latest: advancedBase, wantMessage: eligibilityError},
		{name: "fetch failure", conflict: true, fetchErr: fetchErr, wantFetches: 1, wantErr: fetchErr},
		{name: "aligned pending to green"},
		{name: "conflict without frozen base", conflict: true, unfrozen: true, wantMessage: eligibilityError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, task, repo, _, wsDir := newReviewerFixture(t)
			ctx := t.Context()
			base := reviewFrozenBase
			if tc.unfrozen {
				base = ""
			}
			task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
				current.ReviewedBaseSHA = base
				current.ReviewRounds = 2
				current.BaseDriftRounds = 1
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			latest := engine.GitHub.(*fakeReviewGitHub).pr
			repo.BaseBranch = "dev"
			latest.BaseBranch = repo.BaseBranch
			pending := latest
			pending.ChecksGreen, pending.ChecksPending = false, true
			latest.IsDraft, latest.Conflicting = tc.draft, tc.conflict
			if tc.mismatch {
				latest.BaseSHA = advancedBase
			}
			host := &ciSequenceGitHub{prs: []merge.PullRequest{latest}}
			engine.GitHub = host
			authoritativeBase := tc.latest
			if authoritativeBase == "" {
				authoritativeBase = reviewFrozenBase
			}
			worktrees := &checkWaitWorktrees{latest: authoritativeBase, err: tc.fetchErr}
			engine.Worktrees = worktrees
			engine.CIPollInterval = time.Millisecond
			engine.CIWaitLimit = time.Second

			earliestDeadline := time.Now().Add(engine.CIWaitLimit)
			checked, err := engine.waitForChecks(ctx, &task, repo, Workspace{Dir: wsDir}, pending, reviewCandidateHEAD, base, false)
			if tc.wantMessage != "" {
				if err == nil || err.Error() != tc.wantMessage {
					t.Errorf("waitForChecks error = %v, want %q", err, tc.wantMessage)
				}
			} else if err != tc.wantErr {
				t.Errorf("waitForChecks error = %v, want %v (same error instance)", err, tc.wantErr)
			}
			if tc.fetchErr != nil && !errors.Is(err, fetchCause) {
				t.Errorf("waitForChecks error lost fetch cause: %v", err)
			}
			if tc.wantErr == nil && tc.wantMessage == "" && (!checked.ChecksGreen || checked.HeadSHA != reviewCandidateHEAD) {
				t.Errorf("waitForChecks did not return the green candidate: %+v", checked)
			}
			if len(host.prs) != 0 {
				t.Error("waitForChecks did not poll for the updated PR")
			}
			if worktrees.fetches != tc.wantFetches {
				t.Errorf("FetchBase calls = %d, want %d", worktrees.fetches, tc.wantFetches)
			}
			if worktrees.fetches > 0 && (worktrees.deadline.Before(earliestDeadline) || worktrees.deadline.After(time.Now().Add(engine.CIWaitLimit))) {
				t.Errorf("FetchBase deadline = %v, want the CI wait deadline", worktrees.deadline)
			}

			current, err := engine.Store.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			messages, err := engine.Store.PendingActorMessages(ctx, task.ID, store.LeadActorID(task.ID))
			if err != nil {
				t.Fatal(err)
			}
			if current.ReviewRounds != 2 {
				t.Errorf("review rounds = %d, want 2", current.ReviewRounds)
			}
			if tc.wantErr != baseDriftHandled {
				if current.State != store.Reviewing || current.BaseDriftRounds != 1 || current.ReviewedBaseSHA != base || len(messages) != 0 {
					t.Errorf("unexpected drift effects: state=%s drift rounds=%d baseline=%q Lead mailbox=%d", current.State, current.BaseDriftRounds, current.ReviewedBaseSHA, len(messages))
				}
				return
			}
			if current.State != store.Running || current.BaseDriftRounds != 2 || current.ReviewedBaseSHA != "" {
				t.Errorf("drift transition: state=%s drift rounds=%d baseline=%q", current.State, current.BaseDriftRounds, current.ReviewedBaseSHA)
			}
			if len(messages) != 1 || messages[0].Kind != store.MailboxBaseBranchStale {
				t.Fatalf("Lead mailbox = %+v, want one base_branch_stale event", messages)
			}
			var event baseDriftEvent
			if err := json.Unmarshal(messages[0].Payload, &event); err != nil {
				t.Fatal(err)
			}
			if event.FrozenSHA != base || event.LatestSHA != advancedBase || event.BaseBranch != repo.BaseBranch {
				t.Errorf("drift event = %+v, want frozen=%s latest=%s branch=%s", event, base, advancedBase, repo.BaseBranch)
			}
		})
	}
}
