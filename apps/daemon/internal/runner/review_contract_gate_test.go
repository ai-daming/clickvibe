package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// contractGateGitHub wraps the detached-review fixture GitHub and pins the
// live issue read so each test controls exactly what the contract gate sees.
type contractGateGitHub struct {
	fakeReviewGitHub
	issueBody string
}

func (f *contractGateGitHub) GetIssue(context.Context, config.Repo, string) (issue.Issue, error) {
	return issue.Issue{Repo: "testorg/project", Number: 7, State: "open", Body: f.issueBody}, nil
}

const contractACBody = "## Summary\nDo the fixture thing.\n\n## Acceptance Criteria\n- [ ] first\n- [ ] second\n"

// tickedACBody flips one checkbox status inside the Acceptance Criteria
// section; issueReviewDigest normalizes it away, so the contract stays valid.
const contractTickedACBody = "## Summary\nDo the fixture thing.\n\n## Acceptance Criteria\n- [x] first\n- [ ] second\n"

// changedContractBody edits the summary outside the AC section; the digest
// must differ so the gate detects a changed issue contract.
const contractChangedBody = "## Summary\nDo the fixture thing differently.\n\n## Acceptance Criteria\n- [ ] first\n- [ ] second\n"

func bindContractGate(t *testing.T, engine *Engine, body string) {
	t.Helper()
	engine.GitHub = &contractGateGitHub{
		fakeReviewGitHub: fakeReviewGitHub{pr: engine.GitHub.(*fakeReviewGitHub).pr},
		issueBody:        body,
	}
}

func approvingVerdict(t *testing.T) *review.Verdict {
	t.Helper()
	verdict, err := review.Parse(approveVerdictText())
	if err != nil {
		t.Fatalf("parse approve verdict: %v", err)
	}
	return verdict
}

func TestReviewContractGateBlocksChangedAcceptanceBody(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	bindContractGate(t, engine, contractChangedBody)
	verdict := approvingVerdict(t)
	frozenDigest := issueReviewDigest(contractACBody)

	err := engine.completeReviewBound(t.Context(), &task, repo, Workspace{Dir: wsDir},
		reviewCandidateHEAD, reviewFrozenBase, reviewPRDigest, frozenDigest, verdict, "approved")
	if err != nil {
		t.Fatalf("changed contract must return benignly, got error: %v", err)
	}
	stored, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Reviewing {
		t.Errorf("state after changed contract = %s, want Reviewing", stored.State)
	}
	if stored.ReviewedSHA != "" || stored.ApprovedSHA != "" || stored.ReviewedIssueDigest != "" {
		t.Errorf("changed contract must not persist a verdict: ReviewedSHA=%q ApprovedSHA=%q digest=%q",
			stored.ReviewedSHA, stored.ApprovedSHA, stored.ReviewedIssueDigest)
	}
	if stored.ReviewRounds != 0 {
		t.Errorf("ReviewRounds = %d, want 0 (verdict not applied)", stored.ReviewRounds)
	}
}

func TestReviewContractGateAcceptsPureACTick(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	bindContractGate(t, engine, contractTickedACBody)
	verdict := approvingVerdict(t)
	frozenDigest := issueReviewDigest(contractACBody)

	if err := engine.completeReviewBound(t.Context(), &task, repo, Workspace{Dir: wsDir},
		reviewCandidateHEAD, reviewFrozenBase, reviewPRDigest, frozenDigest, verdict, "approved"); err != nil {
		t.Fatalf("pure AC tick must not invalidate the contract: %v", err)
	}
	stored, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.ReadyToMerge {
		t.Errorf("state after manual approve = %s, want ReadyToMerge", stored.State)
	}
	if stored.ReviewedSHA != reviewCandidateHEAD {
		t.Errorf("ReviewedSHA = %q, want %q", stored.ReviewedSHA, reviewCandidateHEAD)
	}
	if stored.ReviewedIssueDigest != frozenDigest {
		t.Errorf("persisted digest = %q, want frozen %q", stored.ReviewedIssueDigest, frozenDigest)
	}
}

func TestReviewContractGateDefersApproveToPendingHumanReply(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	bindContractGate(t, engine, contractTickedACBody)
	verdict := approvingVerdict(t)
	frozenDigest := issueReviewDigest(contractACBody)

	leadID := store.LeadActorID(task.ID)
	if err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
		if err := tx.CreateActor(&store.Actor{ID: leadID, TaskID: task.ID, Role: "lead"}); err != nil {
			return err
		}
		_, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID:    task.ID,
			ToActorID: leadID,
			Kind:      store.MailboxHumanReply,
			Payload:   []byte(`{"message":"human replied while the review was finishing"}`),
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := engine.completeReviewBound(t.Context(), &task, repo, Workspace{Dir: wsDir},
		reviewCandidateHEAD, reviewFrozenBase, reviewPRDigest, frozenDigest, verdict, "approved"); err != nil {
		t.Fatalf("racing human reply must defer to the Lead benignly: %v", err)
	}
	stored, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Running || stored.ResumeState != store.Reviewing {
		t.Errorf("state = %s ResumeState = %s, want Running with Reviewing resume for Lead adjudication",
			stored.State, stored.ResumeState)
	}
	if stored.ReviewedSHA != reviewCandidateHEAD || stored.ApprovedSHA != "" {
		t.Errorf("staged approval SHAs = ReviewedSHA %q ApprovedSHA %q, want reviewed %q with manual approval left empty",
			stored.ReviewedSHA, stored.ApprovedSHA, reviewCandidateHEAD)
	}
	if stored.ReviewedIssueDigest != frozenDigest {
		t.Errorf("staged digest = %q, want frozen %q", stored.ReviewedIssueDigest, frozenDigest)
	}
	if stored.State == store.ReadyToMerge {
		t.Error("pending human reply must not release a ReadyToMerge attention")
	}
}

// gateSequenceGitHub replays a pending→green GetPR sequence and enqueues a
// natural Lead reply on the second Issue read, after the CI poll returns green
// and while the post-wait rechecks are in progress.
type gateSequenceGitHub struct {
	fakeReviewGitHub
	pendingPR     merge.PullRequest
	prCalls       int
	issueBody     string
	issueReads    int
	onSecondIssue func()
}

func (f *gateSequenceGitHub) GetPR(context.Context, config.Repo, int) (merge.PullRequest, error) {
	f.prCalls++
	if f.prCalls == 1 {
		return f.pendingPR, nil
	}
	return f.pr, nil
}

func (f *gateSequenceGitHub) GetIssue(context.Context, config.Repo, string) (issue.Issue, error) {
	f.issueReads++
	if f.issueReads == 2 && f.onSecondIssue != nil {
		f.onSecondIssue()
	}
	return issue.Issue{Repo: "testorg/project", Number: 7, State: "open", Body: f.issueBody}, nil
}

func TestReviewContractGateLeadStopAfterWaitKeepsProvisionalApprovalUnapplied(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	pending := engine.GitHub.(*fakeReviewGitHub).pr
	pending.ChecksGreen, pending.ChecksPending = false, true
	leadID := store.LeadActorID(task.ID)
	seq := &gateSequenceGitHub{
		fakeReviewGitHub: fakeReviewGitHub{pr: engine.GitHub.(*fakeReviewGitHub).pr},
		pendingPR:        pending,
		issueBody:        contractTickedACBody,
	}
	seq.onSecondIssue = func() {
		err := engine.Store.Change(t.Context(), func(tx *store.Tx) error {
			if err := tx.CreateActor(&store.Actor{ID: leadID, TaskID: task.ID, Role: "lead"}); err != nil {
				return err
			}
			_, err := tx.EnqueueActorMessage(store.ActorMessage{
				TaskID:    task.ID,
				ToActorID: leadID,
				Kind:      store.MailboxHumanReply,
				Payload:   []byte(`{"message":"lead replied while the checks settled"}`),
			})
			return err
		})
		if err != nil {
			t.Errorf("enqueue lead reply: %v", err)
		}
	}
	engine.GitHub = seq
	engine.CIPollInterval = time.Millisecond

	if _, err := engine.Store.UpdateTask(t.Context(), task.ID, store.Reviewing, func(t *store.Task) error {
		t.ReviewRounds = 1
		t.CIRepairRounds = 2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	verdict := approvingVerdict(t)
	frozenDigest := issueReviewDigest(contractACBody)

	if err := engine.completeReviewBound(t.Context(), &task, repo, Workspace{Dir: wsDir},
		reviewCandidateHEAD, reviewFrozenBase, reviewPRDigest, frozenDigest, verdict, "approved"); err != nil {
		t.Fatalf("racing lead stop after the wait must defer benignly: %v", err)
	}
	stored, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Running || stored.ResumeState != store.Reviewing {
		t.Errorf("state = %s ResumeState = %s, want Running with Reviewing resume for Lead adjudication",
			stored.State, stored.ResumeState)
	}
	if stored.ReviewRounds != 1 {
		t.Errorf("ReviewRounds = %d, want 1 (stale verdict not applied)", stored.ReviewRounds)
	}
	if stored.CIRepairRounds != 2 {
		t.Errorf("CIRepairRounds = %d, want 2 (stale reset not applied)", stored.CIRepairRounds)
	}
	if stored.ReviewerVerification != nil {
		t.Errorf("late Lead reply recorded provisional verification: %+v", stored.ReviewerVerification)
	}
	if stored.ReviewedSHA != "" || stored.ApprovedSHA != "" {
		t.Errorf("ReviewedSHA = %q ApprovedSHA = %q, want both empty", stored.ReviewedSHA, stored.ApprovedSHA)
	}
}

func TestReviewContractGateRevalidatesAfterGreenPoll(t *testing.T) {
	const secret = "ghp_postPollFixtureSecret"
	cause := errors.New("connection reset on approval Git fetch")
	for _, scenario := range []string{"Issue contract change", "local HEAD change", "final Git fetch failure"} {
		t.Run(scenario, func(t *testing.T) {
			e, task, repo, worktrees, dir := newReviewerFixture(t)
			ctx := t.Context()
			task, err := e.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
				current.ReviewRounds, current.CIRepairRounds = 1, 2
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			git := &completionBaseWorktrees{WorktreeManager: worktrees, base: reviewFrozenBase}
			e.Worktrees = git
			green := e.GitHub.(*fakeReviewGitHub).pr
			pending := green
			pending.ChecksGreen, pending.ChecksPending = false, true
			seq := &gateSequenceGitHub{
				fakeReviewGitHub: fakeReviewGitHub{pr: green},
				pendingPR:        pending,
				issueBody:        contractACBody,
			}
			seq.onSecondIssue = func() {
				switch scenario {
				case "Issue contract change":
					seq.issueBody = contractChangedBody
				case "local HEAD change":
					worktrees.head[dir] = reviewMovedBase
				case "final Git fetch failure":
					git.fetchErr = fmt.Errorf("%w\r\ntoken=%s %s", cause, secret, strings.Repeat("padding ", 400))
				}
			}
			e.GitHub = seq
			e.CIPollInterval = time.Millisecond

			err = e.completeReviewBound(ctx, &task, repo, Workspace{Dir: dir}, reviewCandidateHEAD,
				reviewFrozenBase, reviewPRDigest, issueReviewDigest(contractACBody), approvingVerdict(t), "approved")
			switch scenario {
			case "Issue contract change":
				if err != nil {
					t.Fatalf("changed contract returned %v", err)
				}
			case "local HEAD change":
				if err == nil || !strings.Contains(err.Error(), "candidate baseline changed") {
					t.Fatalf("moved local HEAD returned %v", err)
				}
			case "final Git fetch failure":
				if !errors.Is(err, merge.ErrFetchBase) || !errors.Is(err, cause) || !strings.Contains(err.Error(), cause.Error()) ||
					strings.Contains(err.Error(), secret) || strings.ContainsAny(err.Error(), "\r\n") || len(err.Error()) > 300 {
					t.Fatalf("final Git fetch lost bounded and redacted cause: %v", err)
				}
				if git.fetches != 2 {
					t.Fatalf("base fetches = %d, want one before and one after external reads", git.fetches)
				}
			}
			if seq.prCalls != 2 || seq.issueReads != 2 {
				t.Fatalf("PR reads=%d Issue reads=%d, want two of each", seq.prCalls, seq.issueReads)
			}
			current, err := e.Store.Task(ctx, task.ID)
			if err != nil || current.Revision != task.Revision || current.State != store.Reviewing ||
				current.ReviewRounds != 1 || current.CIRepairRounds != 2 || current.ReviewerVerification != nil ||
				current.ReviewedSHA != "" || current.ApprovedSHA != "" {
				t.Fatalf("rejected approval changed task: %+v (%v)", current, err)
			}
		})
	}
}

func TestValidateMergeReviewContractReroutesStaleDigest(t *testing.T) {
	engine, task, repo, _, _ := newReviewerFixture(t)
	bindContractGate(t, engine, contractTickedACBody)
	frozenDigest := issueReviewDigest(contractACBody)

	// Manually advance the reviewed candidate into Merging with a bound
	// contract, then re-check it before the merge acts.
	if _, err := engine.Store.UpdateTask(t.Context(), task.ID, store.Reviewing, func(t *store.Task) error {
		t.State = store.Merging
		t.ReviewedSHA = reviewCandidateHEAD
		t.ApprovedSHA = reviewCandidateHEAD
		t.ReviewedBaseSHA = reviewFrozenBase
		t.ReviewedIssueDigest = frozenDigest
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ok, err := engine.validateMergeReviewContract(t.Context(), &task, repo)
	if err != nil || !ok {
		t.Fatalf("matching digest must pass: ok=%v err=%v", ok, err)
	}

	engine.GitHub.(*contractGateGitHub).issueBody = contractChangedBody
	refreshed, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	ok, err = engine.validateMergeReviewContract(t.Context(), &refreshed, repo)
	if err != nil {
		t.Fatalf("stale digest reroute must be benign: %v", err)
	}
	if ok {
		t.Error("stale digest must report false so the review reruns")
	}
	stored, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.State != store.Reviewing {
		t.Errorf("state after stale digest = %s, want Reviewing", stored.State)
	}
	if stored.ReviewedSHA != "" || stored.ApprovedSHA != "" || stored.ReviewedIssueDigest != "" {
		t.Errorf("stale digest must clear the authorization: ReviewedSHA=%q ApprovedSHA=%q digest=%q",
			stored.ReviewedSHA, stored.ApprovedSHA, stored.ReviewedIssueDigest)
	}
	if stored.ReviewedBaseSHA != reviewFrozenBase {
		t.Errorf("ReviewedBaseSHA = %q, want the reviewed base kept %q", stored.ReviewedBaseSHA, reviewFrozenBase)
	}
}
