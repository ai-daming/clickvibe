package runner

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestExternalMergeReviewerEvidenceUsesFrozenCandidate(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	report := fmt.Sprintf(`{"decision":%q,"baseline":%q,"summary":"approved","breakerState":"NORMAL","scopeAudit":"COMPLETE"}`, review.Approve, head)
	for _, test := range []struct {
		name, actual, wantReview, wantAcceptance string
		verification, legacy                     bool
	}{
		{"exact approved head", head, store.MergeEvidenceSatisfied, store.MergeEvidenceSatisfied, false, false},
		{"legacy approval", head, store.MergeEvidenceUnknown, store.MergeEvidenceUnknown, false, true},
		{"verification pause", head, store.MergeEvidenceSatisfied, store.MergeEvidenceMissing, true, false},
		{"newer head after verification pause", strings.Repeat("c", 40), store.MergeEvidenceMissing, store.MergeEvidenceMissing, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := openRunnerStore(t)
			task := newReconTask(t, db, "ck/task-7", nil)
			if err := db.Change(t.Context(), func(tx *store.Tx) error {
				binding := store.ReviewBinding{PRNumber: 2, CandidateSHA: head, BaseSHA: base, BaseBranch: "main", IssueDigest: "frozen"}
				task.State, task.PRNumber, task.ReviewedSHA, task.ReviewedBaseSHA, task.ReviewedIssueDigest = store.ReadyToMerge, 2, head, base, binding.IssueDigest
				task.ReviewReport = report
				if test.legacy {
					task.ReviewedIssueDigest = ""
				}
				if test.verification {
					task.State, task.ResumeState, task.ReviewedSHA = store.NeedsInput, store.Reviewing, ""
				}
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				if test.verification {
					req := review.Requirement{Kind: review.Manual, Name: "browser", Command: "browser fixture"}
					if err := tx.NewReviewVerificationAttention(task, "Missing verification", store.ReviewVerification{
						ReviewBinding: binding, Requirements: review.EvaluateRequirements([]review.Requirement{req}, head, "", nil, nil),
					}); err != nil {
						return err
					}
				}
				return settleExternalMergeEvidence(tx, &task, config.Repo{BaseBranch: "main"}, merge.PullRequest{
					Number: 2, HeadSHA: test.actual, MergeCommitOID: strings.Repeat("d", 40),
					BaseSHA: strings.Repeat("e", 40), // target ref advanced after landing
				})
			}); err != nil {
				t.Fatal(err)
			}
			got := task.ExternalMerge
			if got == nil || got.IndependentReview != test.wantReview || got.AcceptanceEvidence != test.wantAcceptance ||
				(test.verification && (len(got.Requirements) != 1 || got.Requirements[0].Complete)) {
				t.Fatalf("actual candidate evidence=%+v", got)
			}
		})
	}
}
