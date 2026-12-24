package team

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Regression for the two remaining #878 acceptance gaps.
//
// Gap 1: handoffRoundInHistory matches the history round by the raw texts,
// but renderRound cut the conclusion and evidence at 800 bytes — so once
// the previous round section omitted the handoff's body and evidence as
// "carried by the history", the long tail of each was readable nowhere.
// The exact-matched round now renders its conclusion and evidence uncut:
// a long conclusion and long evidence are each fully visible exactly once,
// the handoff-only delivery summary, the queue semantics and the fixed
// invitation view stay intact, and a shorter non-matching round keeps its
// normal bounded rendering.
func TestHandoffExactHistoryRoundKeepsLongTextsReadable(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-longtext"
	j.Digest = "digest-current"
	conclusion := strings.Repeat("The approved round judged the export guard in depth, step ", 24) + "END-OF-LONG-CONCLUSION"
	evidence := strings.Repeat("verified: e2e run log line with the exact candidate and entry, chunk ", 20) + "END-OF-LONG-EVIDENCE"
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: conclusion, Evidence: evidence, Summary: "delivered once",
		Queue: &p.QueueDerivation{Origin: "c0ffee1", OriginBase: "base0000", Synth: "5ynth000", SynthBase: "base0000"},
	}
	j.Rounds = []p.Review{
		{
			Round: 1, Decision: "changes", Reviewer: "audit", Member: "audit",
			Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
			Message:  "first look found a gap",
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityGap, Status: p.StatusOpen, Title: "missing export guard", Detail: "the export path skips the guard", Basis: "read the export code"}},
		},
		{
			Round: 2, Decision: "approve", Reviewer: "review", Member: "review",
			Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
			Message: conclusion, Evidence: evidence,
		},
	}
	if len(conclusion) <= 800 || len(evidence) <= 800 {
		t.Fatalf("fixture texts must exceed the 800-byte cut: %d, %d", len(conclusion), len(evidence))
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo change > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"edited"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", ``, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok","findings":[{"id":"F1","status":"resolved","basis":"guard added in the fix"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	if _, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, tc := range []struct{ name, path string }{
		{"lead", lead[0] + ".lines.in-1.md"},
		{"reviewer", reviewer[0] + ".lines.in-1.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			input := string(in)
			// The long conclusion and the long evidence are each fully
			// readable through their single history rendering — the tail no
			// cutText bound drops.
			for _, want := range []string{
				"Conclusion: " + conclusion,
				"Evidence: " + evidence,
			} {
				if !strings.Contains(input, want) {
					t.Fatalf("%s must read the full %q tail: %s", tc.name, want[len(want)-40:], input[max(0, len(input)-2000):])
				}
			}
			for _, once := range []string{
				"END-OF-LONG-CONCLUSION", "END-OF-LONG-EVIDENCE", "delivered once",
			} {
				if got := strings.Count(input, once); got != 1 {
					t.Fatalf("%s must read %q exactly once, got %d", tc.name, once, got)
				}
			}
			// Handoff-only content stays: the delivery summary and the queue
			// semantics the history has no counterpart for.
			for _, want := range []string{
				"Round summary: delivered once",
				"Machine re-verification",
				"Review and verified facts: the review history below carries them",
				"first look found a gap",
			} {
				if !strings.Contains(input, want) {
					t.Fatalf("%s must keep %q: %s", tc.name, want, input)
				}
			}
			// The dedup itself still applies: no restatement in the previous
			// round section beside the history round.
			for _, banned := range []string{
				"Review: approve: " + conclusion, "Verified facts: " + evidence,
			} {
				if strings.Contains(input, banned) {
					t.Fatalf("%s: matched round must not be restated in the previous round section", tc.name)
				}
			}
			if got := strings.Count(input, "# Review history"); got != 1 {
				t.Fatalf("%s must carry one review history section, got %d", tc.name, got)
			}
		})
	}
}

// Gap 2: the real-device acceptance boundary rule must reach a reviewer's
// one real model request exactly once — through the role prompt, which
// both the default and a custom (spec-replacing) reviewer always get —
// never repeated in full by the three formal review tools beside it. Each
// tool keeps its own action duty plus a short pointer to the role
// instructions.
func TestBoundaryRuleOncePerRealReviewerRequest(t *testing.T) {
	const rule = reviewerEnvironmentBoundary
	tools := toolsForBound("reviewer", false, false, "")
	fullInTools := 0
	for _, d := range tools {
		switch d.Name {
		case "cv_approve", "cv_changes", "cv_wait":
			if strings.Contains(d.Description, rule) {
				fullInTools++
			}
			if !strings.Contains(d.Description, "environment boundary in your role instructions") {
				t.Errorf("%s must point at the role-instruction boundary: %s", d.Name, d.Description)
			}
			// The brief gap classification each tool needs stays, but the
			// full post-deployment wording lives only in the role prompt.
			for _, restated := range []string{
				"no real-device acceptance environment by default",
				"post-deployment", "residual risk", "pre-merge real-device",
			} {
				if strings.Contains(strings.ToLower(d.Description), restated) {
					t.Errorf("%s description restates boundary prose %q", d.Name, restated)
				}
			}
		}
	}
	if fullInTools != 0 {
		t.Fatalf("the full boundary rule must live only in the role prompt, found in %d tools", fullInTools)
	}
	// Default reviewer: role prompt states the complete rule exactly once.
	def := memberInstructions(&team{}, &member{id: "review", role: "reviewer"})
	if n := strings.Count(def, rule); n != 1 {
		t.Fatalf("default reviewer prompt must state the boundary once, found %d", n)
	}
	// Custom reviewer whose definition replaces the professional spec still
	// gets the complete rule once from the role prompt.
	custom := &member{id: "sec", role: "reviewer", prof: &specialist{def: p.Specialist{ID: "secdef", Name: "Security", Prompt: "Review security your own way.", Tools: reviewerToolNames()}, version: "v1"}}
	cin := memberInstructions(&team{}, custom)
	if n := strings.Count(cin, rule); n != 1 {
		t.Fatalf("custom reviewer prompt must state the boundary once, found %d", n)
	}
	if strings.Contains(cin, reviewerSpec) || !strings.Contains(cin, "Review security your own way.") {
		t.Fatalf("custom definition must replace the default spec entirely")
	}
	// The three situations the rule distinguishes stay in the single shared
	// statement: fillable in-environment evidence, deployment-only or
	// unauthorized verification, and the user's explicit usable environment.
	for _, want := range []string{
		"no real-device acceptance environment by default",
		"only for missing evidence the current Runner or an already-authorized environment could supply",
		"post-deployment verification item and residual risk",
		"never report unexecuted checks as passed",
		"pre-merge real-device testing and has provided a usable environment",
		"follows the normal gap and cv_wait rules",
	} {
		if !strings.Contains(rule, want) {
			t.Errorf("shared boundary missing %q", want)
		}
	}
	// Other roles never carry the reviewer boundary.
	for _, role := range []string{"lead", "worker"} {
		if in := instructions(role, toolNames(toolsFor(role, false, false))); strings.Contains(in, rule) {
			t.Errorf("%s prompt must not repeat the reviewer environment boundary", role)
		}
	}
}
