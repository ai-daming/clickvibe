package team

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestReclaimReviewedCandidateContinuesThroughLead(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reason    string
		wantBasis string
		pr        bool
	}{
		{name: "without_ready_receipt", reason: "no archived ready receipt", wantBasis: "no archived ready receipt"},
		{name: "legacy_dispatch", wantBasis: "This claim supplied no verified archived ready evidence."},
		{name: "unavailable_archived_event", reason: "archived ready event unavailable", wantBasis: "archived ready event unavailable", pr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, bin, dir := progressTeamFixture(t)
			base := headSHA(t, repo)
			head := commitFiles(t, repo, base, "reviewed candidate", map[string]string{"feature.txt": "existing work\n"})
			job := baseJob(repo)
			job.Base, job.Head, job.Branch = base, head, "clickvibe/reclaimed-review"
			job.Digest = p.Digest(job.Issue)
			job.ResumeUnavailableReason = tc.reason
			if tc.pr {
				job.PriorPR = p.PR{ID: "783", Head: head, Base: base, Branch: job.Branch}
			}
			job.Rounds = []p.Review{{
				Round: 1, Decision: "approve", Reviewer: "review", Guidance: "fixture",
				Head: head, Base: base, Digest: job.Digest, Message: "historical approval", Evidence: "historical checks",
			}}
			privateGitTestRun(t, repo, "update-ref", "refs/heads/"+job.Branch, head)
			lead := fakeModelIn(t, bin, "lead", `test -f feature.txt || exit 17`, []string{
				`{"name":"cv_integrate","arguments":{}}`,
				`{"name":"cv_review","arguments":{"summary":"review the preserved candidate"}}`,
			})
			reviewer := fakeModelIn(t, bin, "review", `test -f feature.txt || exit 18`, []string{
				`{"name":"cv_approve","arguments":{"summary":"current candidate approved"}}`,
			})
			sink := &memSink{repo: repo, initialRounds: job.Rounds}
			res, err := Run(t.Context(), job, p.Models{Lead: lead, Reviewer: reviewer, TimeoutSeconds: 15}, dir, sink)
			if err != nil || res.Status != "ready" || res.Head != head || res.Review.Round != 2 ||
				res.Review.Base != base || res.Review.Digest != job.Digest || res.Summary != "current candidate approved" {
				t.Fatalf("expected new review and ready result for preserved commit: %+v, %v", res, err)
			}
			for _, turn := range []string{"1", "2"} {
				input := readMemberInput(t, lead[0]+".lines.in-"+turn+".md")
				_, handoff, ok := strings.Cut(input, "# Reclaim handoff\n")
				if !ok {
					t.Errorf("Lead turn %s omitted the reclaim handoff", turn)
				}
				handoff, _, _ = strings.Cut(handoff, "\n# ")
				for _, want := range []string{
					"Current integrated candidate: " + head,
					"Target baseline: " + base,
					"Current issue version: " + job.Digest,
					"Last saved formal candidate: " + head,
					tc.wantBasis,
					"cv_review",
					"gives no basis to assume publishing is underway",
					"verify the platform facts before repeating an external write",
				} {
					if !strings.Contains(handoff, want) {
						t.Errorf("Lead turn %s handoff missing %q", turn, want)
					}
				}
				if !strings.Contains(input, "historical approval") {
					t.Errorf("Lead turn %s lost the historical approval", turn)
				}
				if tc.pr && !strings.Contains(handoff, "PR 783 at "+head) {
					t.Errorf("Lead turn %s omitted the PR observed at claim", turn)
				}
			}
			if invocations(t, bin, "lead") != 2 || invocations(t, bin, "review") != 1 {
				t.Fatal("expected two Lead turns and one fresh independent review")
			}
		})
	}
}

func TestReclaimHandoffLeavesFirstClaimAndArchivedRecoveryOnExistingPaths(t *testing.T) {
	for _, resume := range []bool{false, true} {
		name := "first_claim"
		if resume {
			name = "archived_recovery"
		}
		t.Run(name, func(t *testing.T) {
			repo, bin, dir := progressTeamFixture(t)
			job := baseJob(repo)
			job.Base, job.Branch = headSHA(t, repo), "clickvibe/delivery-control"
			job.Digest = p.Digest(job.Issue)
			if resume {
				job.Head = commitFiles(t, repo, job.Base, "ready candidate", map[string]string{"feature.txt": "ready\n"})
				job.ResumeEvidence = "archived delivery evidence"
				job.Rounds = []p.Review{{
					Round: 1, Decision: "approve", Reviewer: "review", Guidance: "fixture", Head: job.Head,
					Base: job.Base, Digest: job.Digest, Message: "archived approval", Evidence: "review checks",
				}}
				privateGitTestRun(t, repo, "update-ref", "refs/heads/"+job.Branch, job.Head)
			}
			sink := &memSink{repo: repo, initialRounds: job.Rounds}
			lead := fakeModelIn(t, bin, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"nothing to change"}}`})
			reviewer := fakeModelIn(t, bin, "review", "exit 19", nil)
			res, err := Run(t.Context(), job, p.Models{Lead: lead, Reviewer: reviewer, TimeoutSeconds: 15}, dir, sink)
			if err != nil {
				t.Fatal(err)
			}
			if resume {
				if res.Status != "ready" || res.Head != job.Head || res.Evidence != job.ResumeEvidence || res.Review.Round != 1 ||
					invocations(t, bin, "lead") != 0 || invocations(t, bin, "review") != 0 {
					t.Fatalf("archived recovery should return its original result without model calls: %+v", res)
				}
				return
			}
			if res.Status != "no_changes" || invocations(t, bin, "lead") != 1 ||
				strings.Contains(readMemberInput(t, lead[0]+".lines.in-1.md"), "# Reclaim handoff") {
				t.Fatalf("ordinary first claim should finish without a reclaim handoff: %+v", res)
			}
		})
	}
}
