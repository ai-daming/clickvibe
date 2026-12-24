package team

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The handoff is a whole-delivery handoff, so only the complete candidate's
// own delivery round — no kind, no object — can ever be its recorded match.
// A specialist, consult or object record that happens to bind the same
// candidate, baseline, issue version, decision and conclusion is another
// round with its own scope: matching it would present a scoped, advisory or
// partial conclusion as the returned delivery round, in both evidence
// shapes (the record's own verified facts and the publish-generated shape).
func TestHandoffRoundMatchesOnlyWholeDeliveryRounds(t *testing.T) {
	conclusion := "scoped look, same words"
	// Publish-generated evidence of exactly the producer's shape.
	generated := strings.Join([]string{
		"worker w (self-reported summary, commits c, based on b): edit",
		"reviewer: " + conclusion,
		"candidate h",
		"changed files: f.txt",
		"check 0 passed (go test ./...)",
	}, "\n")
	hand := &p.Handoff{Decision: "approve", Head: "h", Base: "b", Digest: "d",
		Message: conclusion, Evidence: generated}
	same := func(extra func(*p.Review)) p.Review {
		r := p.Review{Decision: "approve", Head: "h", Base: "b", Digest: "d",
			Message: conclusion, Evidence: generated}
		if extra != nil {
			extra(&r)
		}
		return r
	}
	cases := []struct {
		name  string
		round p.Review
	}{
		{"specialist round", same(func(r *p.Review) { r.Kind = p.KindSpecialist })},
		{"consult round", same(func(r *p.Review) { r.Kind = p.KindConsult })},
		{"object round", same(func(r *p.Review) { r.Object = "spec.md"; r.ObjectDigest = "dg" })},
	}
	for _, c := range cases {
		t.Run(c.name+" (publish shape)", func(t *testing.T) {
			if _, ok := handoffMatchedRound([]p.Review{c.round}, hand); ok {
				t.Fatalf("%s must never be the handoff's delivery round", c.name)
			}
		})
	}
	// The same scoped records with the handoff's evidence identical to the
	// record's own verified facts never match either.
	plain := &p.Handoff{Decision: "approve", Head: "h", Base: "b", Digest: "d",
		Message: conclusion, Evidence: "own verified facts"}
	scoped := []struct {
		name  string
		round p.Review
	}{
		{"specialist round", same(func(r *p.Review) { r.Kind = p.KindSpecialist; r.Evidence = "own verified facts" })},
		{"consult round", same(func(r *p.Review) { r.Kind = p.KindConsult; r.Evidence = "own verified facts" })},
		{"object round", same(func(r *p.Review) { r.Object = "spec.md"; r.Evidence = "own verified facts" })},
	}
	for _, c := range scoped {
		t.Run(c.name+" (identical evidence)", func(t *testing.T) {
			if _, ok := handoffMatchedRound([]p.Review{c.round}, plain); ok {
				t.Fatalf("%s must never be the handoff's delivery round", c.name)
			}
		})
	}
	// The kind-less, object-less round with the same facts is the match.
	if _, ok := handoffMatchedRound([]p.Review{same(nil)}, hand); !ok {
		t.Fatal("the whole-delivery round with the generated shape must match")
	}
	delivery := same(nil)
	delivery.Evidence = "own verified facts"
	if _, ok := handoffMatchedRound([]p.Review{delivery}, plain); !ok {
		t.Fatal("the whole-delivery round with identical evidence must match")
	}
}

// The frozen invitation view decides alone: a reviewer invited onto a view
// that carries only scope, consult or object records — no whole-delivery
// round — keeps the full handoff round, while a mixed view that already
// carries the delivery round dedupes it. Both render through the real
// reviewer session input.
func runHandoffViewRun(t *testing.T, branch string, hand *p.Handoff, rounds []p.Review) string {
	t.Helper()
	repo, bin, dir := teamBehaviorFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = branch
	j.Digest = "digest-current"
	j.Handoff = hand
	j.Rounds = rounds
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"re-judge the returned round"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo change > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"edited"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", ``, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	if _, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	in, err := os.ReadFile(reviewer[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	return string(in)
}
func TestHandoffFrozenInvitationViewFallbackAndDedupe(t *testing.T) {
	conclusion := "The approved round verified the export guard end to end."
	reviewerEvidence := "verified on the runner: export path"
	publishShaped := func() *p.Handoff {
		h := &p.Handoff{
			Reason: "acceptance changed", Digest: "digest-old",
			Title: "add feature", Body: "the round was judged against this body",
			Head: "c0ffee1", Base: "base0000", Decision: "approve",
			Message: conclusion,
			Evidence: strings.Join([]string{
				"worker dev (self-reported summary, commits deadbee, based on base0000): added the export guard",
				"reviewer: " + conclusion,
				"candidate c0ffee1",
				"changed files: guard.go, guard_test.go",
				"check 0 passed (go test ./...)",
			}, "\n"),
			Summary: conclusion,
		}
		return h
	}
	// Non-delivery records only: a specialist approval of its own scope, a
	// consult opinion and a partial object pass. None of them is the
	// handoff's delivery round, even with every binding fact identical.
	scopedOnly := []p.Review{
		{Round: 1, Decision: "approve", Kind: p.KindSpecialist, Reviewer: "spec", Member: "spec",
			Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
			Assigned: "export scope", Message: "the export scope passed its own checks", Evidence: reviewerEvidence},
		{Round: 2, Decision: "wait", Kind: p.KindConsult, Reviewer: "adv", Member: "adv",
			Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
			Message: "advisory only", Evidence: "read the design"},
		{Round: 3, Decision: "approve", Reviewer: "obj", Member: "obj",
			Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
			Object: "spec.md", Message: "the named object's contents checked out", Evidence: "object contents checked"},
	}
	mixed := append(append([]p.Review(nil), scopedOnly...), p.Review{
		Round: 4, Decision: "approve", Reviewer: "review", Member: "review",
		Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
		Message: conclusion, Evidence: reviewerEvidence,
	})

	t.Run("scoped view keeps the full handoff round", func(t *testing.T) {
		in := runHandoffViewRun(t, "clickvibe/handoff-view-fallback", publishShaped(), scopedOnly)
		for _, want := range []string{
			"Review: approve: " + conclusion,
			"Verified facts: worker dev",
			"Round summary: " + conclusion,
		} {
			if !strings.Contains(in, want) {
				t.Fatalf("a view without the delivery round must keep the full handoff round (%q): %s", want, in)
			}
		}
		if strings.Contains(in, "Review and verified facts: the review history below carries them") {
			t.Fatalf("a view without the delivery round must not be claimed as carrying it: %s", in)
		}
	})

	t.Run("mixed view dedupes the delivery round", func(t *testing.T) {
		in := runHandoffViewRun(t, "clickvibe/handoff-view-mixed", publishShaped(), mixed)
		for _, want := range []string{
			"Review and verified facts: the review history below carries them",
			"Delivery evidence (program-generated at publish",
			"worker dev (self-reported summary, commits deadbee, based on base0000): added the export guard",
			"candidate c0ffee1",
			"changed files: guard.go, guard_test.go",
			"check 0 passed (go test ./...)",
			"Conclusion: " + conclusion,
		} {
			if !strings.Contains(in, want) {
				t.Fatalf("a mixed view with the delivery round must dedupe (%q): %s", want, in)
			}
		}
		for _, banned := range []string{
			"Review: approve: " + conclusion,
			"Verified facts: worker dev",
			"reviewer: " + conclusion,
			"Round summary: " + conclusion,
		} {
			if strings.Contains(in, banned) {
				t.Fatalf("the deduped delivery round must not be restated (%q): %s", banned, in)
			}
		}
		if got := strings.Count(in, conclusion); got != 1 {
			t.Fatalf("the conclusion body must be readable exactly once, got %d: %s", got, in)
		}
	})
}

// The delivery summary is dropped only as a proven duplicate: when the
// evidence shape is not the recognized generated shape, an identical
// summary text stays beside the history pointer.
func TestHandoffUnprovenSummaryStays(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	conclusion := "looked good then"
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/handoff-unproven-summary"
	j.Digest = "digest-current"
	// The matched history round carries the handoff's evidence verbatim (the
	// exact-text shape, not the publish-generated one), while the summary is
	// the same text as the conclusion — a coincidence the program has not
	// proven, so it stays.
	j.Handoff = &p.Handoff{
		Reason: "acceptance changed", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: conclusion, Evidence: "e2e passed then", Summary: conclusion,
	}
	j.Rounds = []p.Review{{Round: 1, Decision: "approve", Reviewer: "review", Member: "review",
		Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
		Message: conclusion, Evidence: "e2e passed then"}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to change"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	if _, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: []string{"true"}, Reviewer: []string{"true"}, TimeoutSeconds: 30}, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	in, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	input := string(in)
	if !strings.Contains(input, "Review and verified facts: the review history below carries them") {
		t.Fatalf("the exact-evidence round must dedupe: %s", input)
	}
	if !strings.Contains(input, "Round summary: "+conclusion) {
		t.Fatalf("an unproven summary must stay beside the history pointer: %s", input)
	}
	if strings.Contains(input, "Delivery evidence (program-generated") {
		t.Fatalf("a non-publish evidence shape must not be labeled as generated: %s", input)
	}
}
