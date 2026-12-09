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
		{"exact pre-snapshot bound approval", head, store.MergeEvidenceSatisfied, store.MergeEvidenceSatisfied, false, false},
		{"newer head after pre-snapshot approval", strings.Repeat("c", 40), store.MergeEvidenceMissing, store.MergeEvidenceUnknown, false, false},
		{"unbound legacy approval", head, store.MergeEvidenceUnknown, store.MergeEvidenceUnknown, false, true},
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

func TestExternalMergeActiveReviewEvidenceOverridesHistoricalReviewer(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, source := range []string{"takeover", "verification", "updated contract without attention"} {
		t.Run(source, func(t *testing.T) {
			db := openRunnerStore(t)
			task := newReconTask(t, db, "ck/task-7", nil)
			oldBinding := store.ReviewBinding{PRNumber: 2, CandidateSHA: head, BaseSHA: base, BaseBranch: "main", IssueDigest: "old-contract"}
			currentBinding := oldBinding
			currentBinding.IssueDigest = "current-contract"
			oldRequirement := review.RequirementStatus{Requirement: review.Requirement{Kind: review.NamedCI, Name: "old-build"}, Complete: true}
			currentRequirements := review.EvaluateRequirements(
				[]review.Requirement{{Kind: review.Manual, Name: "current-browser", Command: "browser fixture"}}, head, head, nil, nil)
			err := db.Change(t.Context(), func(tx *store.Tx) error {
				task.State, task.ResumeState = store.NeedsInput, store.Reviewing
				task.PRNumber, task.ReviewedSHA, task.ReviewedBaseSHA, task.ReviewedIssueDigest = 2, head, base, oldBinding.IssueDigest
				if source == "updated contract without attention" {
					task.ReviewedIssueDigest = currentBinding.IssueDigest
				}
				task.ReviewReport = fmt.Sprintf(`{"decision":%q,"baseline":%q,"summary":"approved","breakerState":"NORMAL","scopeAudit":"COMPLETE"}`, review.Approve, head)
				task.ReviewerVerification = &store.ReviewerVerification{
					ReviewVerification: store.ReviewVerification{ReviewBinding: oldBinding, Requirements: []review.RequirementStatus{oldRequirement}},
					PRDigest:           "old-pr-digest",
				}
				if err := tx.SaveTask(&task); err != nil {
					return err
				}
				switch source {
				case "takeover":
					if err := tx.NewReviewTakeover(task, store.ReviewTakeover{
						ReviewBinding: currentBinding, Requirements: currentRequirements,
					}); err != nil {
						return err
					}
				case "verification":
					if err := tx.NewReviewVerificationAttention(task, "Missing verification", store.ReviewVerification{
						ReviewBinding: currentBinding, Requirements: currentRequirements,
					}); err != nil {
						return err
					}
				}
				return settleExternalMergeEvidence(tx, &task, config.Repo{BaseBranch: "main"}, merge.PullRequest{
					Number: 2, HeadSHA: head, MergeCommitOID: strings.Repeat("d", 40),
				})
			})
			if err != nil {
				t.Fatal(err)
			}
			got := task.ExternalMerge
			if got == nil || got.IndependentReview != store.MergeEvidenceMissing {
				t.Fatalf("historical approval transferred to current contract: %+v", got)
			}
			if source == "updated contract without attention" {
				if got.AcceptanceEvidence != store.MergeEvidenceUnknown || len(got.Requirements) != 0 {
					t.Fatalf("new contract inherited historical verification: %+v", got)
				}
			} else if got.AcceptanceEvidence != store.MergeEvidenceMissing ||
				len(got.Requirements) != 1 || got.Requirements[0] != currentRequirements[0] {
				t.Fatalf("current %s evidence=%+v, want %+v", source, got, currentRequirements)
			}
			if task.ReviewerVerification.Requirements[0] != oldRequirement {
				t.Fatalf("historical evidence changed: %+v", task.ReviewerVerification)
			}
		})
	}
}

func TestExternalMergeRejectsUnrelatedReviewerSnapshot(t *testing.T) {
	for _, field := range []string{"report", "decision", "candidate", "PR", "PR digest", "base SHA", "base branch", "Issue digest", "reviewed SHA"} {
		t.Run(field, func(t *testing.T) {
			binding := store.ReviewBinding{PRNumber: 2, CandidateSHA: strings.Repeat("a", 40),
				BaseSHA: strings.Repeat("b", 40), BaseBranch: "main", IssueDigest: "frozen"}
			reviewed := binding
			reviewed.CandidateSHA = ""
			report := fmt.Sprintf("```json\n{\"decision\":\"WAIT\",\"baseline\":%q,\"summary\":\"waiting\"}\n```", binding.CandidateSHA)
			snapshot := &store.ReviewerVerification{
				ReviewVerification: store.ReviewVerification{ReviewBinding: binding},
				PRDigest:           "frozen-pr",
			}
			task := store.Task{ReviewReport: report, ReviewerVerification: snapshot}
			if got := frozenReviewerDecision(&task, reviewed); got != review.Wait {
				t.Fatalf("valid fenced report decision=%q", got)
			}
			switch field {
			case "report":
				task.ReviewReport = "unrelated report"
			case "decision":
				task.ReviewReport = strings.Replace(report, review.Wait, "UNKNOWN", 1)
			case "candidate":
				snapshot.CandidateSHA = strings.Repeat("c", 40)
			case "PR":
				snapshot.PRNumber++
			case "PR digest":
				snapshot.PRDigest = ""
			case "base SHA":
				snapshot.BaseSHA = strings.Repeat("d", 40)
			case "base branch":
				snapshot.BaseBranch = "other"
			case "Issue digest":
				snapshot.IssueDigest = "updated"
			case "reviewed SHA":
				reviewed.CandidateSHA = binding.CandidateSHA
			}
			if got := frozenReviewerDecision(&task, reviewed); got != "" {
				t.Fatalf("unrelated snapshot accepted with decision=%q", got)
			}
		})
	}
}
