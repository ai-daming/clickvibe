package runner

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestExternalMergeFromReviewerHumanWait(t *testing.T) {
	newHead := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, decision, head, resume string
		completeManual               bool
		designTrip                   bool
	}{
		{name: "WAIT newer candidate", decision: review.Wait, head: newHead, resume: store.Reviewing},
		{name: "WAIT same candidate with missing Browser QA", decision: review.Wait, head: reviewCandidateHEAD, resume: store.Reviewing},
		{name: "WAIT same candidate with all evidence", decision: review.Wait, head: reviewCandidateHEAD, resume: store.Reviewing, completeManual: true},
		{name: "Changes Required reaches round cap", decision: review.ChangesRequired, head: newHead, resume: store.Running},
		{name: "Changes Required escalates design trip", decision: review.ChangesRequired, head: newHead, resume: store.Running, designTrip: true},
		{name: "Approve with missing evidence", decision: review.Approve, head: reviewCandidateHEAD, resume: store.Reviewing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, task, repo, _, wsDir := newReviewerFixture(t)
			repo.MaxReviewRounds = 1
			body := contractACBody + "\n## Verification\n- Manual: Browser QA | browser fixture\n- CI: integration\n"
			bindContractGate(t, engine, body)
			host := engine.GitHub.(*contractGateGitHub)
			host.pr.Checks = []merge.CheckEvidence{{Name: "integration", Conclusion: "SUCCESS"}}
			verdict := approvingVerdict(t)
			verdict.Decision, verdict.DecisionBrief = tc.decision, "Fixture requires human attention."
			verdict.Findings = []string{}
			wantTrips := 0
			if tc.designTrip {
				repo.MaxReviewRounds, repo.MaxConsecutiveDesignTrips = 3, 1
				verdict.BreakerState = designTrippedBreaker
				wantTrips = 1
			}
			if tc.completeManual {
				verdict.ManualEvidence = []review.ManualEvidence{{
					Name: "Browser QA", CandidateSHA: reviewCandidateHEAD, Command: "browser fixture",
					Result: "pass", EvidenceURL: "https://example.test/browser-evidence",
				}}
			}
			raw, err := json.Marshal(verdict)
			if err != nil {
				t.Fatal(err)
			}
			binding := store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: reviewCandidateHEAD,
				BaseSHA: reviewFrozenBase, BaseBranch: repo.BaseBranch, IssueDigest: issueReviewDigest(body)}
			if err := engine.completeReviewBound(ctx, &task, repo, Workspace{Dir: wsDir},
				binding.CandidateSHA, binding.BaseSHA, reviewPRDigest, binding.IssueDigest, verdict, string(raw)); err != nil {
				t.Fatal(err)
			}
			wantRounds := 0
			if tc.decision == review.Wait {
				if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
					return engine.routeLeadAnswer(tx, task, leadResult{Status: "answer", Summary: "The remaining blocker needs human input."})
				}); err != nil {
					t.Fatal(err)
				}
				task, err = engine.Store.Task(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				wantRounds = 1
			}
			if task.State != store.NeedsInput || task.ResumeState != tc.resume || task.ReviewReport != string(raw) ||
				task.ReviewedSHA != "" || task.ApprovedSHA != "" || task.ReviewRounds != wantRounds || task.ConsecutiveDesignTrips != wantTrips {
				t.Fatalf("unexpected reviewer wait: %+v", task)
			}
			attention, err := engine.Store.OpenAttention(ctx, task.ID)
			if err != nil || attention.Kind != store.NeedsInput || attention.ReviewTakeover() != nil ||
				(attention.ReviewVerification() != nil) != (tc.decision == review.Approve) {
				t.Fatalf("unexpected attention: %+v, error=%v", attention, err)
			}

			repo.Enabled = true
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			lifecycle := &approvalMergeLifecycle{pr: merge.PullRequest{
				Number: task.PRNumber, URL: task.PRURL, HeadBranch: task.Branch, BaseBranch: repo.BaseBranch,
				HeadSHA: tc.head, BaseSHA: strings.Repeat("c", 40), MergeCommitOID: strings.Repeat("b", 40),
				State: "merged", SameRepositoryHead: true,
			}}
			engine.GitHub = lifecycle
			if err := engine.ObserveExternalMerge(ctx, task); err != nil {
				t.Fatal(err)
			}
			got, err := engine.Store.Task(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if lifecycle.reads != 1 || got.State != store.Merged || got.ResumeState != "" ||
				got.ReviewReport != string(raw) || got.ReviewRounds != wantRounds || got.ReviewedSHA != "" || got.ApprovedSHA != "" ||
				got.ReviewedBaseSHA != binding.BaseSHA || got.ReviewedIssueDigest != binding.IssueDigest || got.ConsecutiveDesignTrips != wantTrips {
				t.Fatalf("merge altered the historical review: task=%+v, reads=%d", got, lifecycle.reads)
			}
			if _, err := engine.Store.OpenAttention(ctx, task.ID); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("obsolete attention still open: %v", err)
			}
			history := got.ReviewerVerification
			if history == nil || history.ReviewBinding != binding || history.PRDigest != reviewPRDigest ||
				len(history.Requirements) != 2 || history.Requirements[0].Name != "Browser QA" ||
				history.Requirements[0].Complete != tc.completeManual || history.Requirements[1].Name != "integration" ||
				!history.Requirements[1].Complete {
				t.Fatalf("historical requirements changed: %+v", history)
			}

			wantItems := slices.Clone(history.Requirements)
			if tc.head != binding.CandidateSHA {
				wantItems[0].Complete, wantItems[0].Deficit = false, "requires manual evidence recorded on the exact reviewed candidate"
				wantItems[1].Complete, wantItems[1].Deficit = false, "requires a fresh CI snapshot showing a successful matching job on this candidate"
			}
			wantIndependent, wantAcceptance := store.MergeEvidenceMissing, store.MergeEvidenceMissing
			if tc.decision == review.Approve {
				wantIndependent = store.MergeEvidenceSatisfied
			}
			if tc.completeManual {
				wantAcceptance = store.MergeEvidenceSatisfied
			}
			evidence := got.ExternalMerge
			if evidence == nil || evidence.CandidateSHA != tc.head || evidence.MergeCommitSHA != lifecycle.pr.MergeCommitOID ||
				evidence.IndependentReview != wantIndependent || evidence.AcceptanceEvidence != wantAcceptance ||
				!slices.Equal(evidence.Requirements, wantItems) {
				t.Fatalf("merged evidence=%+v, want independent=%s acceptance=%s items=%+v",
					evidence, wantIndependent, wantAcceptance, wantItems)
			}
			t.Logf("external merge: %+v; historical requirements: %+v", evidence, history.Requirements)
		})
	}
}
