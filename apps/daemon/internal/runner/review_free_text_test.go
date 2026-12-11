package runner

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const freeTextVerification = "## Verification\n- 运行 ./measure 并保留报告"

type unavailableReviewIssue struct{ *fakeReviewGitHub }

func (unavailableReviewIssue) GetIssue(context.Context, config.Repo, string) (issue.Issue, error) {
	return issue.Issue{}, errors.New("fixture unavailable\nAuthorization: Bearer review-read-secret")
}

func TestFreeTextVerificationApprovalReadFailure(t *testing.T) {
	engine, task, _, _, _ := newReviewerFixture(t)
	engine.GitHub = unavailableReviewIssue{engine.GitHub.(*fakeReviewGitHub)}
	ctx := t.Context()
	task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(task *store.Task) error {
		task.State = store.Merging
		task.ReviewedSHA, task.ReviewedBaseSHA = reviewCandidateHEAD, reviewFrozenBase
		task.ReviewedIssueDigest = issueReviewDigest(freeTextVerification)
		task.ReviewReport = approveVerdictText()
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Run(ctx, task); err != nil {
		t.Fatal(err)
	}
	task, err = engine.Store.Task(ctx, task.ID)
	if err != nil || task.State != store.Reconcile || task.ApprovedSHA != "" || task.PendingEffect != "" ||
		!strings.Contains(task.ReconcileReason, "merge review contract check") ||
		!strings.Contains(task.ReconcileReason, "fixture unavailable") ||
		strings.ContainsAny(task.ReconcileReason, "\r\n") || strings.Contains(task.ReconcileReason, "review-read-secret") {
		t.Fatalf("unsafe read failure: state=%s effect=%q reason=%q err=%v", task.State, task.PendingEffect, task.ReconcileReason, err)
	}
}

func TestFreeTextVerificationAllowsIndependentApprovalAndLanding(t *testing.T) {
	engine, task, repo, _, dir := newReviewerFixture(t)
	bindContractGate(t, engine, freeTextVerification)
	verdict := approvingVerdict(t)
	verdict.Verification = []string{"./measure passed"}
	report, err := json.Marshal(verdict)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := engine.completeReviewBound(ctx, &task, repo, Workspace{Dir: dir},
		reviewCandidateHEAD, reviewFrozenBase, reviewPRDigest, issueReviewDigest(freeTextVerification),
		verdict, string(report)); err != nil {
		t.Fatal(err)
	}
	if task.State != store.ReadyToMerge || task.ReviewedSHA != reviewCandidateHEAD || task.ApprovedSHA != "" ||
		task.ReviewReport != string(report) {
		t.Fatalf("free-text review did not retain its evidence and advance to ordinary merge approval: %+v", task)
	}

	task, err = engine.Store.UpdateTask(ctx, task.ID, store.ReadyToMerge, func(task *store.Task) error {
		task.State, task.ApprovedSHA = store.Merging, task.ReviewedSHA
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := engine.GitHub.(*contractGateGitHub).pr
	if proceed, err := engine.validateLandingReview(ctx, &task, repo, &snapshot, "", false); err != nil || !proceed {
		t.Fatalf("hosted landing evidence gate: proceed=%v err=%v", proceed, err)
	}
	for _, state := range []string{store.MergeQueued, store.MergePublishing} {
		entry := store.MergeQueueEntry{TaskID: task.ID, Head: reviewCandidateHEAD, Base: reviewFrozenBase, State: state}
		if err := engine.CheckQueuedReviewIssue(ctx, entry); err != nil {
			t.Fatalf("queue evidence gate in %s: %v", state, err)
		}
	}
}

func TestExplicitVerificationBlocksPreviouslyAcceptedLanding(t *testing.T) {
	body := freeTextVerification + "\n- Manual: measurement | ./measure"
	for _, mode := range []string{"hosted approval", "hosted landing", "queue", "queue replay"} {
		t.Run(mode, func(t *testing.T) {
			engine, task, repo, _, _ := newReviewerFixture(t)
			bindContractGate(t, engine, body)
			ctx := t.Context()
			current, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(t *store.Task) error {
				t.State = store.Merging
				t.ReviewedSHA, t.ApprovedSHA = reviewCandidateHEAD, reviewCandidateHEAD
				if mode == "hosted approval" {
					t.ApprovedSHA = ""
				}
				t.ReviewedBaseSHA = reviewFrozenBase
				t.ReviewedIssueDigest = issueReviewDigest(body)
				t.ReviewReport = approveVerdictText()
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "hosted approval":
				if err := engine.merge(ctx, &current, repo); err != nil {
					t.Fatal(err)
				}
			case "hosted landing":
				snapshot := engine.GitHub.(*contractGateGitHub).pr
				proceed, err := engine.validateLandingReview(ctx, &current, repo, &snapshot, "", false)
				if err != nil || proceed {
					t.Fatalf("hosted landing without command evidence: proceed=%v err=%v", proceed, err)
				}
			default:
				entry := store.MergeQueueEntry{TaskID: task.ID, Head: reviewCandidateHEAD, Base: reviewFrozenBase,
					State: store.MergeQueued}
				if mode == "queue replay" {
					entry.State = store.MergePublishing
				}
				err := engine.CheckQueuedReviewIssue(ctx, entry)
				if mode == "queue replay" {
					if err == nil || errors.Is(err, store.ErrConflict) {
						t.Fatalf("queue replay must retain uncertain publish and report missing evidence: %v", err)
					}
				} else if !errors.Is(err, store.ErrConflict) {
					t.Fatalf("fresh queue landing without command evidence: %v", err)
				}
			}
			current, err = engine.Store.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "queue replay" {
				if current.State != store.Merging || current.ApprovedSHA != reviewCandidateHEAD {
					t.Fatalf("queue replay changed authorization: %+v", current)
				}
				return
			}
			attention, err := engine.Store.OpenAttention(ctx, task.ID)
			if err != nil || current.State != store.NeedsInput || current.ApprovedSHA != "" {
				t.Fatalf("landing deficit state=%s approved=%q attention=%+v err=%v",
					current.State, current.ApprovedSHA, attention, err)
			}
			detail := attention.ReviewVerification()
			if detail == nil || len(detail.Requirements) != 1 || detail.Requirements[0].Name != "measurement" ||
				detail.Requirements[0].Complete {
				t.Fatalf("landing deficit = %+v", detail)
			}
		})
	}
}
