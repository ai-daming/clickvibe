package team

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A returned round's conclusion joins the review history (#878). When the
// handoff's complete formal round is already recorded there, the previous
// round section restates only why the round returned, the issue version it
// was judged against, the reviewed candidate and baseline and the machine
// evidence bound to that candidate; the conclusion body, verified facts and
// round summary are carried once, by the history round. An older round by
// another reviewer keeps its own conclusion and findings.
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
			Message: "looked good then", Evidence: "reviewer basis then",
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
		"# Review history", "looked good then", "reviewer basis then",
		"first look found a gap", "missing export guard", "the export path skips the guard",
	} {
		if !strings.Contains(input, want) {
			t.Fatalf("handoff round must keep %q in the input: %s", want, input)
		}
	}
	for _, banned := range []string{
		"Review: approve: looked good then",
		"Verified facts: e2e passed then",
		"Round summary: delivered once",
	} {
		if strings.Contains(input, banned) {
			t.Fatalf("history-recorded round must not be restated in the previous round section (%q): %s", banned, input)
		}
	}
	reviewInput := readMemberInput(t, reviewer[0]+".lines.in-1.md")
	for _, banned := range []string{"Verified facts: e2e passed then", "Round summary: delivered once"} {
		if strings.Contains(reviewInput, banned) {
			t.Fatalf("reviewer must read the round once, from the history (%q): %s", banned, reviewInput)
		}
	}
	if !strings.Contains(reviewInput, "# Review history") || !strings.Contains(reviewInput, "looked good then") {
		t.Fatalf("reviewer must still carry the history round: %s", reviewInput)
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

// The deduplication match is exact: invitations and resets never conclude,
// an empty handoff decision never matches, and every binding fact —
// candidate, baseline, issue version, decision, conclusion — must be
// equal.
func TestHandoffRoundInHistoryMatchingRules(t *testing.T) {
	hand := &p.Handoff{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "m"}
	round := p.Review{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "m"}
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
		{"other conclusion", []p.Review{{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: "x"}}, false},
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
}
