package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type laggingSnapshotHost struct {
	*strictPRHost
	staleHead                  string
	deliveryReads, reviewReads int
}

func (h *laggingSnapshotHost) GetPRDelivery(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	h.deliveryReads++
	pr, err := h.strictPRHost.GetPR(ctx, repo, number)
	if h.deliveryReads == 1 {
		pr.HeadSHA = h.staleHead
	}
	return pr, err
}

func (h *laggingSnapshotHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	h.reviewReads++
	pr, err := h.strictPRHost.GetPR(ctx, repo, number)
	if h.reviewReads == 1 {
		pr.HeadSHA = h.staleHead
	}
	return pr, err
}

func TestPushedPRHeadSnapshotConverges(t *testing.T) {
	f := newStrictFixture(t, "manual")
	stale := f.commitCandidate("previous")
	head := f.commitCandidate("current")
	f.seedPR17()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedBaseSHA = f.originBase()
		task.PendingEffect = "push:" + head
		task.ReviewRounds = 2
	})
	task := f.claimQueued()
	host := &laggingSnapshotHost{strictPRHost: f.host, staleHead: stale}
	f.engine.GitHub = host
	if err := f.engine.afterPush(f.ctx, &task, f.repo, head); err != nil {
		t.Fatalf("confirm delivered candidate: %v", err)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil || current.State != store.Reviewing || current.PendingEffect != "" || current.ReviewRounds != 2 {
		t.Fatalf("delivery state = %+v, error = %v", current, err)
	}
	if host.deliveryReads != 2 || host.reviewReads != 0 || host.branchReads != 1 ||
		host.bodyEdits != 0 || host.published != 0 || host.finds != 0 {
		t.Fatalf("reads delivery=%d review=%d branch=%d searches=%d, writes body=%d create=%d",
			host.deliveryReads, host.reviewReads, host.branchReads, host.finds, host.bodyEdits, host.published)
	}
}

func TestReviewEntryGitDriftWinsOverStaleHead(t *testing.T) {
	f := newStrictFixture(t, "manual")
	stale := f.commitCandidate("previous")
	f.commitCandidate("current")
	f.seedPR17()
	frozen := f.originBase()
	f.host.frozenBase = frozen
	f.advanceOrigin("review-entry")
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedBaseSHA = frozen
		task.ResumeState = store.Reviewing
		task.ReviewRounds = 2
	})
	task := f.claimQueued()
	host := &laggingSnapshotHost{strictPRHost: f.host, staleHead: stale}
	f.engine.GitHub = host
	if err := f.engine.review(f.ctx, &task, f.repo); err != nil {
		t.Fatalf("review entry: %v", err)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil || current.State != store.Running || current.ReviewedBaseSHA != "" ||
		current.ReviewRounds != 2 || current.BaseDriftRounds != 1 || f.reviews != 0 {
		t.Fatalf("drift state = %+v, reviewer calls = %d, error = %v", current, f.reviews, err)
	}
	mail, err := f.db.PendingActorMessages(f.ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(mail) != 1 || mail[0].Kind != store.MailboxBaseBranchStale {
		t.Fatalf("drift mailbox = %+v, error = %v", mail, err)
	}
	var event baseDriftEvent
	if err := json.Unmarshal(mail[0].Payload, &event); err != nil || event.FrozenSHA != frozen || event.LatestSHA != f.originBase() {
		t.Fatalf("drift evidence = %+v, error = %v", event, err)
	}
}

type snapshotTestHost struct {
	GitHub
	branch func(context.Context, config.Repo, string) (string, bool, error)
	review func(context.Context, config.Repo, int) (merge.PullRequest, error)
}

func (h snapshotTestHost) GetBranchSHA(ctx context.Context, repo config.Repo, branch string) (string, bool, error) {
	return h.branch(ctx, repo, branch)
}

func (h snapshotTestHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return h.review(ctx, repo, number)
}

func TestOpenPRSnapshotConvergenceFailures(t *testing.T) {
	const head = "1111111111111111111111111111111111111111"
	const stale = "2222222222222222222222222222222222222222"
	const secret = "ghp_fixtureSecretToken"
	readCause := errors.New("network reset reading GitHub")
	diagnostic := fmt.Errorf("%w\ntoken=%s %s", readCause, secret, strings.Repeat("padding ", 400))
	task := store.Task{PRNumber: 17, Branch: "candidate"}
	repo := config.Repo{Repo: "example/project", BaseBranch: "dev"}
	initial := merge.PullRequest{Number: 17, URL: "https://example.test/pull/17", State: "open",
		HeadBranch: task.Branch, BaseBranch: repo.BaseBranch, HeadSHA: stale, SameRepositoryHead: true}

	for _, tc := range []struct {
		name                   string
		alter                  func(*merge.PullRequest)
		proven, missing, moved bool
		cancel, cancelOnRead   bool
		branchErr, readErr     error
		wantCause              error
		want                   string
		wantBranch, wantReads  int
	}{
		{name: "exhausted", proven: true, wantReads: 2, want: "after 3 reads"},
		{name: "cancel at branch proof", cancel: true, want: "context canceled", wantCause: context.Canceled, wantBranch: 1},
		{name: "cancel during PR read", proven: true, cancelOnRead: true, want: "context canceled", wantCause: context.Canceled, wantReads: 1},
		{name: "wrong number", alter: func(pr *merge.PullRequest) { pr.Number++ }, want: "number expected #17, got #18"},
		{name: "wrong head branch", alter: func(pr *merge.PullRequest) { pr.HeadBranch = secret }, want: "head branch"},
		{name: "wrong base branch", alter: func(pr *merge.PullRequest) { pr.BaseBranch = secret }, want: "base branch"},
		{name: "closed", alter: func(pr *merge.PullRequest) { pr.State = "closed" }, want: "open state changed to closed"},
		{name: "merged", alter: func(pr *merge.PullRequest) { pr.State = "merged" }, want: "open state changed to merged"},
		{name: "unknown state", alter: func(pr *merge.PullRequest) { pr.State = secret }, want: "open state changed to <invalid>"},
		{name: "cross repository", alter: func(pr *merge.PullRequest) { pr.SameRepositoryHead = false }, want: "same repository"},
		{name: "branch missing", missing: true, wantBranch: 1, want: "got <missing>"},
		{name: "branch moved", moved: true, wantBranch: 1, want: "did not confirm the pushed branch"},
		{name: "branch read failure", branchErr: diagnostic, wantCause: readCause, wantBranch: 1, want: "network reset reading GitHub"},
		{name: "PR reread failure", proven: true, readErr: diagnostic, wantCause: readCause, wantReads: 1, want: "refresh PR snapshot: network reset reading GitHub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pr := initial
			if tc.alter != nil {
				tc.alter(&pr)
			}
			branchReads, reads := 0, 0
			host := snapshotTestHost{
				branch: func(_ context.Context, r config.Repo, branch string) (string, bool, error) {
					branchReads++
					if r.Repo != repo.Repo || branch != task.Branch {
						t.Fatalf("branch proof used %s:%s", r.Repo, branch)
					}
					if tc.cancel {
						cancel()
					}
					if tc.moved {
						return stale, true, nil
					}
					return head, !tc.missing, tc.branchErr
				},
				review: func(_ context.Context, r config.Repo, number int) (merge.PullRequest, error) {
					reads++
					if r.Repo != repo.Repo || number != task.PRNumber {
						t.Fatalf("PR reread used %s#%d", r.Repo, number)
					}
					if tc.cancelOnRead {
						cancel()
						pr.HeadSHA = head
					}
					return pr, tc.readErr
				},
			}
			e := Engine{GitHub: host}
			_, err := e.convergeOpenPR(ctx, &task, repo, pr, head, tc.proven, host.GetPR)
			if err == nil || !strings.Contains(err.Error(), tc.want) ||
				!strings.Contains(err.Error(), "head expected "+shortSHA(head)+", got "+shortSHA(stale)) ||
				strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), secret) || len(err.Error()) > 260 ||
				(tc.wantCause != nil && !errors.Is(err, tc.wantCause)) {
				t.Fatalf("unexpected diagnostic: %v", err)
			}
			if branchReads != tc.wantBranch || reads != tc.wantReads {
				t.Fatalf("branch proof reads = %d, PR rereads = %d; want %d, %d", branchReads, reads, tc.wantBranch, tc.wantReads)
			}
		})
	}
}

type reviewBaseFailureWorktrees struct {
	WorktreeManager
	cause error
}

func (w reviewBaseFailureWorktrees) FetchBase(context.Context, config.Repo, Workspace) (string, error) {
	return "", w.cause
}

func TestReviewEntryPreservesGitBaseFetchFailure(t *testing.T) {
	f := newStrictFixture(t, "manual")
	head := f.commitCandidate("candidate")
	f.seedPR17()
	frozen := f.originBase()
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ReviewedBaseSHA, task.ResumeState, task.ReviewRounds = frozen, store.Reviewing, 2
	})
	task := f.claimQueued()
	cause := errors.New("connection reset during Git fetch")
	const secret = "ghp_fetchFixtureSecret"
	f.engine.Worktrees = reviewBaseFailureWorktrees{WorktreeManager: f.engine.Worktrees,
		cause: fmt.Errorf("%w\ntoken=%s %s", cause, secret, strings.Repeat("padding ", 400))}
	host := &laggingSnapshotHost{strictPRHost: f.host, staleHead: head}
	f.engine.GitHub = host
	err := f.engine.review(f.ctx, &task, f.repo)
	if !errors.Is(err, cause) || !errors.Is(err, merge.ErrFetchBase) ||
		!strings.Contains(err.Error(), cause.Error()) || strings.Contains(err.Error(), secret) ||
		strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 300 {
		t.Fatalf("review entry lost the bounded Git failure: %v", err)
	}
	current, err := f.db.Task(f.ctx, task.ID)
	if err != nil || current.State != store.Reviewing || current.ReviewRounds != 2 ||
		current.BaseDriftRounds != 0 || current.ReviewedBaseSHA != frozen || host.reviewReads != 0 || f.reviews != 0 {
		t.Fatalf("failed fetch started PR review or mutated task: task=%+v reads=%d reviews=%d err=%v",
			current, host.reviewReads, f.reviews, err)
	}
	mail, err := f.db.PendingActorMessages(f.ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil || len(mail) != 0 {
		t.Fatalf("failed fetch enqueued drift mail: %+v, error = %v", mail, err)
	}
}
