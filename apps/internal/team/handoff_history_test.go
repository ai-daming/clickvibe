package team

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A returned round's conclusion joins the review history (#878). When the
// handoff's complete formal round is already recorded there — candidate,
// baseline, issue version, decision, conclusion body and verified facts
// all equal — the previous round section restates only why the round
// returned, the issue version it was judged against, the reviewed
// candidate and baseline, the machine evidence bound to that candidate
// and the round summary, which no review record carries; the conclusion
// body and verified facts are carried once, by the history round. An
// older round by another reviewer keeps its own conclusion and findings.
func TestHandoffRoundDeduplicatedAgainstReviewHistory(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-history-dedup"
	j.Digest = "digest-current"
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: "looked good then", Evidence: "e2e passed then", Summary: "delivered once",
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
			Message: "looked good then", Evidence: "e2e passed then",
		},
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
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	input := string(in1)
	for _, want := range []string{
		"# Previous round", "acceptance changed", "the round was judged against this body",
		"c0ffee1", "base0000", "Machine re-verification",
		"Round summary: delivered once",
		"# Review history", "looked good then", "e2e passed then",
		"first look found a gap", "missing export guard", "the export path skips the guard",
	} {
		if !strings.Contains(input, want) {
			t.Fatalf("handoff round must keep %q in the input: %s", want, input)
		}
	}
	for _, banned := range []string{
		"Review: approve: looked good then",
		"Verified facts: e2e passed then",
	} {
		if strings.Contains(input, banned) {
			t.Fatalf("history-recorded round must not be restated in the previous round section (%q): %s", banned, input)
		}
	}
	// The delivery summary has no counterpart on a review record, so it is
	// preserved once, beside the history pointer — never duplicated.
	if got := strings.Count(input, "Round summary: delivered once"); got != 1 {
		t.Fatalf("round summary must occur exactly once, got %d: %s", got, input)
	}
	if !strings.Contains(input, "Review and verified facts: the review history below carries them") {
		t.Fatalf("deduped handoff must point at the history round: %s", input)
	}
	reviewInput := readMemberInput(t, reviewer[0]+".lines.in-1.md")
	for _, banned := range []string{"Verified facts: e2e passed then"} {
		if strings.Contains(reviewInput, banned) {
			t.Fatalf("reviewer must read the verified facts once, from the history (%q): %s", banned, reviewInput)
		}
	}
	if got := strings.Count(reviewInput, "Round summary: delivered once"); got != 1 {
		t.Fatalf("reviewer must read the round summary once, got %d: %s", got, reviewInput)
	}
	if !strings.Contains(reviewInput, "# Review history") || !strings.Contains(reviewInput, "looked good then") {
		t.Fatalf("reviewer must still carry the history round: %s", reviewInput)
	}
}

// Regression for the #878 information-loss bug, on the actually rendered
// Lead and Reviewer inputs: when the returned round's complete formal
// history round matches exactly, the conclusion body, the machine
// evidence and the delivery summary are three distinct strings, and each
// one must reach each reader exactly once — never omitted (the old dedup
// dropped the handoff's evidence), never restated in the previous round
// section beside its history record.
func TestHandoffExactHistoryRoundServesLeadAndReviewerOnce(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-history-once"
	j.Digest = "digest-current"
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: "looked good then", Evidence: "e2e passed then", Summary: "delivered once",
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
			Message: "looked good then", Evidence: "e2e passed then",
		},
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
			// Each distinct value reaches the reader through exactly one
			// channel: the conclusion body and machine evidence only by the
			// history round, the delivery summary only by the previous round
			// section beside the history pointer.
			for _, want := range []string{
				"Conclusion: looked good then", "Evidence: e2e passed then",
				"Round summary: delivered once",
				"Review and verified facts: the review history below carries them",
			} {
				if !strings.Contains(input, want) {
					t.Fatalf("%s must read %q: %s", tc.name, want, input)
				}
			}
			for _, once := range []string{
				"looked good then", "e2e passed then", "delivered once",
				"Review and verified facts: the review history below carries them",
			} {
				if got := strings.Count(input, once); got != 1 {
					t.Fatalf("%s must read %q exactly once, got %d: %s", tc.name, once, got, input)
				}
			}
			for _, banned := range []string{
				"Review: approve: looked good then", "Verified facts: e2e passed then",
			} {
				if strings.Contains(input, banned) {
					t.Fatalf("history-recorded round must not be restated in the previous round section (%q): %s", banned, input)
				}
			}
		})
	}
}

// A handoff without review history keeps the full review conclusion,
// verified facts and round summary — a missing history is never rendered
// as already recorded.
func TestHandoffWithoutHistoryKeepsFullRound(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-no-history"
	j.Digest = "digest-current"
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: "looked good then", Evidence: "e2e passed then", Summary: "delivered once",
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to change"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	if _, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	input := string(in1)
	for _, want := range []string{
		"# Previous round", "acceptance changed", "Review: approve: looked good then",
		"Verified facts: e2e passed then", "Round summary: delivered once",
	} {
		if !strings.Contains(input, want) {
			t.Fatalf("handoff without history must keep %q: %s", want, input)
		}
	}
	if strings.Contains(input, "# Review history") {
		t.Fatalf("no history must render no history section: %s", input)
	}
}

// A history that does not name the handoff's exact round — here a
// different conclusion body on the same candidate — is incomplete for the
// handoff, so the full review, verified facts and round summary stay in
// the previous round section beside the history.
func TestHandoffWithIncompleteHistoryKeepsFullRound(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-partial-history"
	j.Digest = "digest-current"
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: "looked good then", Evidence: "e2e passed then", Summary: "delivered once",
	}
	j.Rounds = []p.Review{{
		Round: 1, Decision: "approve", Reviewer: "review", Member: "review",
		Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
		Message: "a different conclusion body",
	}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to change"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	if _, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	input := string(in1)
	for _, want := range []string{
		"# Review history", "a different conclusion body",
		"Review: approve: looked good then", "Verified facts: e2e passed then", "Round summary: delivered once",
	} {
		if !strings.Contains(input, want) {
			t.Fatalf("incomplete history must keep the full handoff round (%q): %s", want, input)
		}
	}
}

// A history round that diverges on the verified facts — same candidate,
// decision and conclusion body, different evidence — does not represent
// the handoff's round: the full review, verified facts and round summary
// stay in the previous round section beside the history.
func TestHandoffWithDivergentEvidenceKeepsFullRound(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-divergent-evidence"
	j.Digest = "digest-current"
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: "looked good then", Evidence: "e2e passed then", Summary: "delivered once",
	}
	j.Rounds = []p.Review{{
		Round: 1, Decision: "approve", Reviewer: "review", Member: "review",
		Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
		Message: "looked good then", Evidence: "checked on the runner only",
	}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to change"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	if _, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	input := string(in1)
	for _, want := range []string{
		"# Review history", "checked on the runner only",
		"Review: approve: looked good then", "Verified facts: e2e passed then", "Round summary: delivered once",
	} {
		if !strings.Contains(input, want) {
			t.Fatalf("divergent evidence must keep the full handoff round (%q): %s", want, input)
		}
	}
	if strings.Contains(input, "Review and verified facts: the review history below carries them") {
		t.Fatalf("divergent evidence must not be claimed as carried by the history: %s", input)
	}
}

// A history round that lacks the handoff's verified facts does not
// represent the handoff's round either: the handoff's stated evidence is
// never silently dropped because the record happens to share the rest.
func TestHandoffWithMissingEvidenceInHistoryKeepsFullRound(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-missing-evidence"
	j.Digest = "digest-current"
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: "looked good then", Evidence: "e2e passed then", Summary: "delivered once",
	}
	j.Rounds = []p.Review{{
		Round: 1, Decision: "approve", Reviewer: "review", Member: "review",
		Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
		Message: "looked good then",
	}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to change"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	if _, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	input := string(in1)
	for _, want := range []string{
		"# Review history", "Review: approve: looked good then",
		"Verified facts: e2e passed then", "Round summary: delivered once",
	} {
		if !strings.Contains(input, want) {
			t.Fatalf("history lacking the handoff's evidence must keep the full handoff round (%q): %s", want, input)
		}
	}
	if strings.Contains(input, "Review and verified facts: the review history below carries them") {
		t.Fatalf("missing evidence must not be claimed as carried by the history: %s", input)
	}
}

// The deduplication match is exact: invitations and resets never conclude,
// an empty handoff decision never matches, and every binding fact —
// candidate, baseline, issue version, decision, conclusion and verified
// facts — must be equal.
func TestHandoffRoundInHistoryMatchingRules(t *testing.T) {
	hand := &p.Handoff{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "m", Evidence: "e"}
	round := p.Review{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "m", Evidence: "e"}
	cases := []struct {
		name   string
		rounds []p.Review
		want   bool
	}{
		{"no history", nil, false},
		{"exact match", []p.Review{round}, true},
		{"invitation never concludes", []p.Review{{Decision: p.DecisionInvite, Head: "h", Base: "b", Digest: "d", Message: "m"}}, false},
		{"reset never concludes", []p.Review{{Decision: p.DecisionReset, Head: "h", Base: "b", Digest: "d"}}, false},
		{"other candidate", []p.Review{{Decision: "approve", Head: "x", Base: "b", Digest: "d", Message: "m"}}, false},
		{"other baseline", []p.Review{{Decision: "approve", Head: "h", Base: "x", Digest: "d", Message: "m"}}, false},
		{"other issue version", []p.Review{{Decision: "approve", Head: "h", Base: "b", Digest: "x", Message: "m"}}, false},
		{"other decision", []p.Review{{Decision: "changes", Head: "h", Base: "b", Digest: "d", Message: "m"}}, false},
		{"other conclusion", []p.Review{{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "x", Evidence: "e"}}, false},
		{"divergent verified facts", []p.Review{{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "m", Evidence: "x"}}, false},
		{"history lacks the handoff's verified facts", []p.Review{{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "m"}}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := handoffRoundInHistory(c.rounds, hand); got != c.want {
				t.Fatalf("handoffRoundInHistory = %v, want %v", got, c.want)
			}
		})
	}
	if handoffRoundInHistory([]p.Review{round}, nil) {
		t.Fatal("no handoff never matches")
	}
	if handoffRoundInHistory([]p.Review{round}, &p.Handoff{Head: "h", Base: "b", Digest: "d", Message: "m"}) {
		t.Fatal("a handoff without a decision never matches a conclusion")
	}
	// Identical absent evidence on both sides is an exact match: the round
	// genuinely carries everything the handoff states.
	noEvidence := p.Review{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "m"}
	if !handoffRoundInHistory([]p.Review{noEvidence}, &p.Handoff{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "m"}) {
		t.Fatal("empty verified facts on both sides must match exactly")
	}
}
