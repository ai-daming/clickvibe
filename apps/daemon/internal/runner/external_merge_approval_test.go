package runner

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type approvalMergeLifecycle struct {
	GitHub
	pr    merge.PullRequest
	reads int
}

func (f *approvalMergeLifecycle) GetPRLifecycle(context.Context, config.Repo, int) (merge.PullRequest, error) {
	f.reads++
	return f.pr, nil
}

func TestExternalMergeFromOrdinaryReviewerApproval(t *testing.T) {
	newHead := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, head, independent, acceptance string
		empty                               bool
	}{
		{"newer candidate", newHead, store.MergeEvidenceMissing, store.MergeEvidenceMissing, false},
		{"reviewed candidate", reviewCandidateHEAD, store.MergeEvidenceSatisfied, store.MergeEvidenceSatisfied, false},
		{"newer candidate with known empty requirements", newHead, store.MergeEvidenceMissing, store.MergeEvidenceSatisfied, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine, task, repo, _, wsDir := newReviewerFixture(t)
			body := contractACBody
			verdict := approvingVerdict(t)
			if !tc.empty {
				body += "\n## Verification\n- Manual: Browser QA | browser fixture\n- CI: integration\n"
				verdict.ManualEvidence = []review.ManualEvidence{{
					Name: "Browser QA", CandidateSHA: reviewCandidateHEAD, Command: "browser fixture",
					Result: "pass", EvidenceURL: "https://example.test/browser-evidence",
				}}
			}
			bindContractGate(t, engine, body)
			host := engine.GitHub.(*contractGateGitHub)
			host.pr.Checks = []merge.CheckEvidence{{Name: "integration", Conclusion: "SUCCESS"}}
			report, err := json.Marshal(verdict)
			if err != nil {
				t.Fatal(err)
			}
			binding := store.ReviewBinding{PRNumber: task.PRNumber, CandidateSHA: reviewCandidateHEAD,
				BaseSHA: reviewFrozenBase, BaseBranch: repo.BaseBranch, IssueDigest: issueReviewDigest(body)}
			if err := engine.completeReviewBound(ctx, &task, repo, Workspace{Dir: wsDir},
				binding.CandidateSHA, binding.BaseSHA, reviewPRDigest, binding.IssueDigest, verdict, string(report)); err != nil {
				t.Fatal(err)
			}
			if task.State != store.ReadyToMerge || task.ReviewedSHA != binding.CandidateSHA {
				t.Fatalf("approval state=%s reviewed_sha=%s", task.State, task.ReviewedSHA)
			}
			attention, err := engine.Store.OpenAttention(ctx, task.ID)
			if err != nil || attention.Kind != store.AttentionReadyToMerge ||
				attention.ReviewVerification() != nil || attention.ReviewTakeover() != nil {
				t.Fatalf("ordinary approval attention=%+v error=%v", attention, err)
			}
			if tc.empty {
				if err := engine.Store.Change(ctx, func(tx *store.Tx) error {
					return tx.ResolveAttention(attention, "test", "")
				}); err != nil {
					t.Fatal(err)
				}
			}

			repo.Enabled = true
			engine.ResolveRepo = func(context.Context, string) (config.Repo, error) { return repo, nil }
			// Settlement can only read the narrow lifecycle projection.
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
			historical := got.ReviewerVerification
			if lifecycle.reads != 1 || got.State != store.Merged || got.ReviewedSHA != binding.CandidateSHA ||
				got.ReviewedBaseSHA != binding.BaseSHA || got.ReviewedIssueDigest != binding.IssueDigest ||
				got.ReviewReport != string(report) || historical == nil || historical.ReviewBinding != binding ||
				historical.PRDigest != reviewPRDigest {
				t.Fatalf("historical approval changed: task=%+v verification=%+v reads=%d", got, historical, lifecycle.reads)
			}
			wantHistorical := []review.RequirementStatus{}
			wantItems := []review.RequirementStatus{}
			if !tc.empty {
				wantHistorical = []review.RequirementStatus{
					{Requirement: review.Requirement{Kind: "manual", Name: "Browser QA", Command: "browser fixture"}, Complete: true},
					{Requirement: review.Requirement{Kind: "ci", Name: "integration"}, Complete: true},
				}
				wantItems = slices.Clone(wantHistorical)
				if tc.head != binding.CandidateSHA {
					wantItems[0].Complete, wantItems[0].Deficit = false, "requires manual evidence recorded on the exact reviewed candidate"
					wantItems[1].Complete, wantItems[1].Deficit = false, "requires a fresh CI snapshot showing a successful matching job on this candidate"
				}
			}
			if historical.Requirements == nil || !slices.Equal(historical.Requirements, wantHistorical) {
				t.Fatalf("historical requirements=%+v, want %+v", historical.Requirements, wantHistorical)
			}
			evidence := got.ExternalMerge
			if evidence == nil || evidence.CandidateSHA != tc.head || evidence.MergeCommitSHA != lifecycle.pr.MergeCommitOID ||
				evidence.IndependentReview != tc.independent || evidence.AcceptanceEvidence != tc.acceptance ||
				evidence.Requirements == nil || !slices.Equal(evidence.Requirements, wantItems) {
				t.Fatalf("merged evidence=%+v, want requirements %+v", evidence, wantItems)
			}
			wire, err := json.Marshal(evidence)
			if err != nil {
				t.Fatal(err)
			}
			if tc.head == newHead && !tc.empty {
				const wantWire = `"requirements":[{"kind":"manual","name":"Browser QA","command":"browser fixture","complete":false,"deficit":"requires manual evidence recorded on the exact reviewed candidate"},{"kind":"ci","name":"integration","complete":false,"deficit":"requires a fresh CI snapshot showing a successful matching job on this candidate"}]`
				if !strings.Contains(string(wire), wantWire) {
					t.Fatalf("unexpected per-item JSON: %s", wire)
				}
			}
			t.Logf("external_merge=%s; original binding=%+v, PR digest=%s, completed=%+v",
				wire, historical.ReviewBinding, historical.PRDigest, historical.Requirements)
		})
	}
}
