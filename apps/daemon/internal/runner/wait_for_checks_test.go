package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
	credential := "ghp_leakedtokenvalue"
	oversized := strings.Repeat("artifact padding ", 512)
	fetchErr := fmt.Errorf("runner: fetch base branch: %w\ntoken=%s diagnostics=%s", fetchCause, credential, oversized)
	for _, tc := range []struct {
		name                                string
		conflict, draft, mismatch, unfrozen bool
		staleHead, behind                   bool
		latest                              string
		fetchErr                            error
		wantFetches                         int
		wantErr                             error
		wantMessage                         string
	}{
		{name: "conflict with stale aligned snapshot", conflict: true, latest: advancedBase, wantFetches: 1, wantErr: baseDriftHandled},
		{name: "conflict and stale head share the Git gate", conflict: true, staleHead: true, latest: advancedBase, wantFetches: 1, wantErr: baseDriftHandled},
		{name: "conflict and mismatch share a fetch", conflict: true, mismatch: true, latest: advancedBase, wantFetches: 1, wantErr: baseDriftHandled},
		{name: "snapshot mismatch alone detects drift", mismatch: true, latest: advancedBase, wantFetches: 1, wantErr: baseDriftHandled},
		{name: "snapshot mismatch without drift", mismatch: true, wantFetches: 1, wantErr: merge.ErrStaleReview},
		{name: "conflict_and_mismatch_without_drift", conflict: true, mismatch: true, wantFetches: 1, wantMessage: eligibilityError},
		{name: "conflict on current base", conflict: true, wantFetches: 1, wantMessage: eligibilityError},
		{name: "real conflict and stale head", conflict: true, staleHead: true, wantFetches: 1, wantMessage: eligibilityError},
		{name: "behind signal with aligned stale base", behind: true, latest: advancedBase, wantFetches: 1, wantErr: baseDriftHandled},
		{name: "draft", draft: true, wantMessage: eligibilityError},
		{name: "draft with stale head", draft: true, staleHead: true, latest: advancedBase, wantMessage: eligibilityError},
		{name: "draft with mismatch", draft: true, conflict: true, mismatch: true, latest: advancedBase, wantMessage: eligibilityError},
		{name: "fetch failure", conflict: true, fetchErr: fetchErr, wantFetches: 1, wantErr: fetchErr},
		{name: "aligned pending to green", wantFetches: 1},
		{name: "green poll still shows old base", latest: advancedBase, wantFetches: 1, wantErr: baseDriftHandled},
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
			if tc.behind {
				latest.MergeStatus = "BEHIND"
				latest.ChecksGreen, latest.ChecksPending = false, true
			}
			if tc.staleHead {
				latest.HeadSHA = advancedBase
				latest.SameRepositoryHead = true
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
			} else if !errors.Is(err, tc.wantErr) {
				t.Errorf("waitForChecks error = %v, want %v (errors.Is match)", err, tc.wantErr)
			}
			if tc.fetchErr != nil {
				if !errors.Is(err, fetchCause) {
					t.Errorf("waitForChecks error lost fetch cause: %v", err)
				}
				if text := err.Error(); !strings.Contains(text, "connection reset by peer") || strings.Contains(text, credential) || strings.Contains(text, "\n") || len(text) > 512 {
					t.Errorf("waitForChecks error text not bounded and redacted: %q", text)
				}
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

func TestWaitForChecksConvergesCandidateHead(t *testing.T) {
	e, task, repo, _, wsDir := newReviewerFixture(t)
	green := e.GitHub.(*fakeReviewGitHub).pr
	green.SameRepositoryHead = true
	pending := green
	pending.ChecksGreen, pending.ChecksPending = false, true
	stale := green
	stale.HeadSHA = reviewMovedBase
	e.CIPollInterval, e.CIWaitLimit = time.Millisecond, 3*time.Second
	base := &checkWaitWorktrees{latest: reviewFrozenBase}
	e.Worktrees = base
	reads, proofs := 0, 0
	e.GitHub = snapshotTestHost{
		branch: func(_ context.Context, actual config.Repo, branch string) (string, bool, error) {
			proofs++
			if actual.Repo != repo.Repo || branch != task.Branch {
				t.Fatalf("proved %s:%s", actual.Repo, branch)
			}
			return reviewCandidateHEAD, true, nil
		},
		review: func(_ context.Context, actual config.Repo, number int) (merge.PullRequest, error) {
			reads++
			if actual.Repo != repo.Repo || number != task.PRNumber {
				t.Fatalf("read %s#%d", actual.Repo, number)
			}
			if reads == 1 {
				return stale, nil
			}
			return green, nil
		},
	}
	checked, err := e.waitForChecks(t.Context(), &task, repo, Workspace{Dir: wsDir},
		pending, reviewCandidateHEAD, reviewFrozenBase, false)
	if err != nil || !checked.ChecksGreen || checked.HeadSHA != reviewCandidateHEAD || reads != 2 || proofs != 1 || base.fetches != 1 {
		t.Fatalf("CI convergence: PR=%+v reads=%d proofs=%d base fetches=%d err=%v", checked, reads, proofs, base.fetches, err)
	}
}

func TestWaitForChecksStopsWhenConvergenceSupersedesReview(t *testing.T) {
	for _, tc := range []struct {
		name  string
		green bool
	}{
		{name: "green", green: true},
		{name: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, task, repo, _, wsDir := newReviewerFixture(t)
			ctx := t.Context()
			task, err := e.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
				current.CIRepairRounds = 2
				current.ReviewedBaseSHA = reviewFrozenBase
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			pr := e.GitHub.(*fakeReviewGitHub).pr
			pr.SameRepositoryHead = true
			pending := pr
			pending.ChecksGreen, pending.ChecksPending = false, true
			pr.ChecksGreen = tc.green
			e.CIPollInterval = time.Millisecond
			reads := 0
			var cancelled store.Task
			e.GitHub = snapshotTestHost{
				branch: func(context.Context, config.Repo, string) (string, bool, error) {
					return reviewCandidateHEAD, true, nil
				},
				review: func(ctx context.Context, _ config.Repo, _ int) (merge.PullRequest, error) {
					reads++
					if reads == 1 {
						stale := pending
						stale.HeadSHA = reviewMovedBase
						return stale, nil
					}
					var err error
					cancelled, err = e.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
						current.State = store.Cancelled
						return nil
					})
					return pr, err
				},
			}

			_, err = e.waitForChecks(ctx, &task, repo, Workspace{Dir: wsDir},
				pending, reviewCandidateHEAD, reviewFrozenBase, false)
			if !errors.Is(err, errReviewSuperseded) || reads != 2 || task.State != store.Cancelled {
				t.Fatalf("CI wait = %v after %d reads, task state=%s, want superseded after two reads", err, reads, task.State)
			}
			current, err := e.Store.Task(ctx, task.ID)
			if err != nil || current.State != store.Cancelled || current.Revision != cancelled.Revision ||
				current.CIRepairRounds != cancelled.CIRepairRounds || current.ReviewRounds != 0 ||
				current.ReviewedSHA != "" || current.ApprovedSHA != "" {
				t.Fatalf("superseded wait changed task: %+v (%v)", current, err)
			}
		})
	}
}
