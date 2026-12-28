package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestReviewSharedProtocolTestEvidence(t *testing.T) {
	for _, missingResult := range []bool{false, true} {
		name := "reviewer-finds-omitted-caller"
		if missingResult {
			name = "program-refuses-missing-planned-result"
		}
		t.Run(name, func(t *testing.T) {
			repo, bin, dir := reviewFlowFixture(t)
			commitFile(t, repo, "main", "shared-protocol", "version=v1\n", "shared protocol")
			commitFile(t, repo, "main", "caller-a.sh", `test "$(cat shared-protocol)" = version=v2`, "caller A")
			base := commitFile(t, repo, "main", "caller-b.sh", `test "$(sed -n 's/^version=//p' shared-protocol)" = v2`, "caller B")
			j := baseJob(repo)
			j.Base = base
			j.Issue.Body = "Move the shared protocol to v2 and verify both callers accept it."
			j.Branch = "clickvibe/" + name
			plan := `{"reason":"shared protocol changed","items":[{"id":"caller-a/sync","reason":"reads shared protocol"}]}`
			if missingResult {
				plan = `{"reason":"shared protocol changed","items":[{"id":"caller-a/sync","reason":"reads shared protocol"},{"id":"caller-b/sync","reason":"parses shared protocol version"}]}`
			}
			result := `{"items":[{"id":"caller-a/sync","status":"passed","source":"stdout"}]}`
			j.Project.Checks = [][]string{{"sh", "-ec", "sh caller-a.sh && echo 'caller A accepted v2'\n" + writeCheckTestEvidence("CV_CHECK_RESULTS_PATH", result)}}
			checkBaseline := fmt.Sprintf(`test "$CV_CHECK_BASELINE" = %q && test "$CV_CHECK_CANDIDATE" != "$CV_CHECK_BASELINE" && `, base)
			j.Project.CheckEvidence = map[int]p.CheckEvidenceConfig{0: {
				Plan: []string{"sh", "-ec", checkBaseline + writeCheckTestEvidence("CV_CHECK_PLAN_PATH", plan)}, Results: true,
			}}
			leadActions := []string{
				`{"name":"cv_assign","arguments":{"assignments":[{"id":"worker","task":"update the shared protocol"}]}}`,
				`{"name":"cv_review","arguments":{"summary":"judge both affected callers"}}`,
			}
			if missingResult {
				leadActions = append(leadActions, `{"name":"cv_needs_input","arguments":{"summary":"stop after recording the missing result"}}`)
			} else {
				leadActions = append(leadActions, `{"name":"cv_review","arguments":{"summary":"confirm caller B with targeted verification"}}`)
			}
			lead := fakeModelIn(t, bin, "lead", "", leadActions)
			worker := fakeModelIn(t, bin, "worker", "echo version=v2 > shared-protocol", []string{
				`{"name":"cv_done","arguments":{"summary":"protocol v2"}}`,
			})
			reviewer := fakeModelIn(t, bin, "review", `grep -q 'Project test evidence from the local Runner' "$d.in-$n.md" || exit 15
grep -q 'reads shared protocol' "$d.in-$n.md" || exit 16
grep -q 'reported "caller-a/sync": passed' "$d.in-$n.md" || exit 17
if [ "$n" = 2 ]; then
  sh caller-b.sh || exit 18
fi`, []string{
				`{"name":"cv_wait","arguments":{"summary":"the plan omitted caller B","findings":[{"severity":"gap","title":"caller-b/sync is missing","detail":"caller-b.sh parses the changed shared protocol and has no matching execution result"}]}}`,
				`{"name":"cv_approve","arguments":{"summary":"both affected callers verified","findings":[{"id":"F1","severity":"gap","title":"caller-b/sync is missing","status":"resolved","basis":"ran sh caller-b.sh against the same candidate and confirmed v2"}]}}`,
			})
			sink := newExecFactsSink(t, repo)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			res, err := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
			if err != nil && (!missingResult || !errors.Is(err, context.Canceled)) {
				t.Fatalf("Run: %v", err)
			}
			if missingResult {
				if res.Status == "ready" || len(publishes(&sink.memSink)) != 0 || modelTurns(&sink.memSink, "review") != 0 ||
					!sink.hasEvent("check", "caller-b/sync: missing result") {
					t.Fatalf("missing selected caller must block delivery with a specific cause: %+v %v", res, sink.kinds())
				}
				return
			}
			recs := rounds(&sink.recSink)
			if res.Status != "ready" || len(recs) != 2 || recs[0].Decision != "wait" || recs[1].Decision != "approve" || recs[0].Head != recs[1].Head {
				t.Fatalf("omission should open a gap, then resolve on the same candidate: %+v %+v", res, recs)
			}
			if !sink.hasEvent("note", "caller-b/sync is missing") {
				t.Fatal("the missing caller did not reach the Lead")
			}
			if n := countEvents(&sink.memSink, "check", "check 0 ("); n != 1 {
				t.Fatalf("caller A's project check ran %d times for the same delivery", n)
			}
			if n := modelTurns(&sink.memSink, "review"); n != 2 {
				t.Fatalf("the existing Reviewer should judge the initial submission and gap verification, got %d turns", n)
			}
			leadPrompt, err := os.ReadFile(lead[0] + ".lines.in-3.md")
			if err != nil || !strings.Contains(string(leadPrompt), "caller-b/sync is missing") {
				t.Fatalf("Lead did not receive actionable rework evidence: %v", err)
			}
		})
	}
}
