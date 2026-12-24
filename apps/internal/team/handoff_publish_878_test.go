package team

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The real publish→handoff shape (#878): publishWithWorkers sets the
// result's Summary to the review's own conclusion and joins the worker,
// conclusion, candidate, changed-files and check lines into one generated
// Evidence string; the Server's round snapshots copy both verbatim into the
// Handoff. The recorded history round carries the reviewer's own verified
// facts instead, so the pre-fix exact-text match never fired for a real
// ordinary return and the full fallback restated the conclusion in the
// Review line, the generated evidence and the Round summary beside the
// history. These tests use exactly that publish→handoff field shape and the
// actually rendered Lead and Reviewer inputs.
func publishShapedHandoff(conclusion string) *p.Handoff {
	return &p.Handoff{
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
		Queue:   &p.QueueDerivation{Origin: "c0ffee1", OriginBase: "base0000", Synth: "5ynth000", SynthBase: "base0000"},
	}
}

func publishShapedRounds(conclusion, reviewerEvidence string) []p.Review {
	return []p.Review{
		{
			Round: 1, Decision: "changes", Reviewer: "audit", Member: "audit",
			Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
			Message:  "first look found a gap",
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityGap, Status: p.StatusOpen, Title: "missing export guard", Detail: "the export path skips the guard", Basis: "read the export code"}},
		},
		{
			Round: 2, Decision: "approve", Reviewer: "review", Member: "review",
			Head: "c0ffee1", Base: "base0000", Digest: "digest-old",
			Message: conclusion, Evidence: reviewerEvidence,
		},
	}
}

func runPublishShapedHandoff(t *testing.T, repo, bin, dir, branch string, hand *p.Handoff, rounds []p.Review) (string, string) {
	t.Helper()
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
		`{"name":"cv_approve","arguments":{"summary":"ok","findings":[{"id":"F1","status":"resolved","basis":"guard verified again"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}
	if _, err := Run(t.Context(), j, models, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	read := func(path string) string {
		t.Helper()
		in, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(in)
	}
	return read(lead[0] + ".lines.in-1.md"), read(reviewer[0] + ".lines.in-1.md")
}

// The ordinary real return: the generated conclusion line and the delivery
// summary (the same generated copy of the conclusion) are omitted as proven
// duplicates, every unique machine fact survives, and the conclusion body is
// readable exactly once — from the matched history round, uncut — for both
// the Lead and the Reviewer.
func TestPublishShapedHandoffCarriesConclusionOnce(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	conclusion := "The approved round verified the export guard end to end: the reviewer ran the export path, the failure-path tests and the project checks on the exact candidate."
	reviewerEvidence := "verified on the runner: ran the export path against the exact candidate, failure-path tests included"
	hand := publishShapedHandoff(conclusion)
	leadIn, reviewIn := runPublishShapedHandoff(t, repo, bin, dir, "clickvibe/handoff-publish-shape", hand,
		publishShapedRounds(conclusion, reviewerEvidence))
	for _, in := range []string{leadIn, reviewIn} {
		for _, want := range []string{
			"# Previous round", "acceptance changed", "the round was judged against this body",
			"Review and verified facts: the review history below carries them",
			"Delivery evidence (program-generated at publish",
			"worker dev (self-reported summary, commits deadbee, based on base0000): added the export guard",
			"candidate c0ffee1",
			"changed files: guard.go, guard_test.go",
			"check 0 passed (go test ./...)",
			"Machine re-verification",
			"# Review history",
			"Conclusion: " + conclusion,
			"Evidence: " + reviewerEvidence,
			"first look found a gap",
		} {
			if !strings.Contains(in, want) {
				t.Fatalf("publish-shaped handoff must keep %q: %s", want, in)
			}
		}
		// Proven duplicates: the generated conclusion line inside the
		// evidence and the identical delivery summary.
		for _, banned := range []string{
			"reviewer: " + conclusion,
			"Round summary: " + conclusion,
			"Review: approve: " + conclusion,
			"Verified facts: worker dev",
		} {
			if strings.Contains(in, banned) {
				t.Fatalf("proven duplicate must not be restated (%q): %s", banned, in)
			}
		}
		if got := strings.Count(in, conclusion); got != 1 {
			t.Fatalf("the conclusion body must be readable exactly once, got %d: %s", got, in)
		}
		// The unique machine facts stay unique.
		for _, once := range []string{
			"worker dev (self-reported summary, commits deadbee, based on base0000)",
			"changed files: guard.go, guard_test.go",
		} {
			if got := strings.Count(in, once); got != 1 {
				t.Fatalf("%q must occur exactly once, got %d", once, got)
			}
		}
	}
}

// A multi-line conclusion — the publish evidence joins it into one
// "reviewer: ..." segment spanning several lines — is still recognized and
// removed exactly once, with the surrounding machine lines intact.
func TestPublishShapedHandoffMultiLineConclusion(t *testing.T) {
	repo, bin, dir := teamBehaviorFixture(t)
	conclusion := "The approved round verified the export guard.\nSecond paragraph: the failure-path tests and the project checks ran on the exact candidate."
	reviewerEvidence := "verified on the runner: export path and failure-path tests"
	hand := publishShapedHandoff(conclusion)
	in, _ := runPublishShapedHandoff(t, repo, bin, dir, "clickvibe/handoff-publish-multiline", hand,
		publishShapedRounds(conclusion, reviewerEvidence))
	if got := strings.Count(in, conclusion); got != 1 {
		t.Fatalf("multi-line conclusion must be readable exactly once, got %d: %s", got, in)
	}
	if strings.Contains(in, "reviewer: The approved round") {
		t.Fatalf("the generated multi-line conclusion segment must be removed once: %s", in)
	}
	for _, want := range []string{
		"worker dev (self-reported summary, commits deadbee, based on base0000): added the export guard",
		"candidate c0ffee1",
		"changed files: guard.go, guard_test.go",
		"check 0 passed (go test ./...)",
		"Conclusion: " + conclusion,
	} {
		if !strings.Contains(in, want) {
			t.Fatalf("multi-line publish shape must keep %q: %s", want, in)
		}
	}
}

// Structural recognition stays conservative: a handoff whose evidence
// resembles the publish shape but diverges from the record — another
// conclusion behind the generated line, a missing candidate line, a missing
// changed-files line, a twice-occurring conclusion segment, an empty
// evidence — never matches, and the full fallback review, verified facts and
// summary are kept.
func TestPublishShapedHandoffNonMatchingKeepsFullRound(t *testing.T) {
	conclusion := "The approved round verified the export guard end to end."
	reviewerEvidence := "verified on the runner: export path"
	base := publishShapedHandoff(conclusion)
	cases := []struct {
		name string
		hand func() *p.Handoff
	}{
		{"divergent generated conclusion", func() *p.Handoff {
			h := *base
			h.Evidence = strings.Replace(h.Evidence, "reviewer: "+conclusion, "reviewer: a different round's conclusion", 1)
			return &h
		}},
		{"missing candidate line", func() *p.Handoff {
			h := *base
			h.Evidence = strings.Replace(h.Evidence, "candidate c0ffee1\n", "", 1)
			return &h
		}},
		{"missing changed-files line", func() *p.Handoff {
			h := *base
			h.Evidence = strings.Replace(h.Evidence, "changed files: guard.go, guard_test.go\n", "", 1)
			return &h
		}},
		{"twice the conclusion segment", func() *p.Handoff {
			h := *base
			h.Evidence += "\nreviewer: " + conclusion
			return &h
		}},
		{"empty evidence", func() *p.Handoff {
			h := *base
			h.Evidence = ""
			return &h
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo, bin, dir := teamBehaviorFixture(t)
			in, _ := runPublishShapedHandoff(t, repo, bin, dir, "clickvibe/handoff-publish-fallback", c.hand(),
				publishShapedRounds(conclusion, reviewerEvidence))
			for _, want := range []string{
				"Review: approve: " + conclusion,
				"Round summary: " + conclusion,
				"Evidence: " + reviewerEvidence,
			} {
				if !strings.Contains(in, want) {
					t.Fatalf("non-matching evidence must keep the full handoff round (%q): %s", want, in)
				}
			}
			if strings.Contains(in, "Review and verified facts: the review history below carries them") {
				t.Fatalf("non-matching evidence must not be claimed as carried by the history: %s", in)
			}
		})
	}
}

// publishDeliveryEvidence recognizes and strips only the exact generated
// shape; every deviation reports false so nothing opaque is ever cut.
func TestPublishDeliveryEvidenceShapeRules(t *testing.T) {
	conclusion := "approved"
	rec := p.Review{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: conclusion, Evidence: "own facts"}
	mk := func(evidence string) *p.Handoff {
		return &p.Handoff{Decision: "approve", Head: "h", Base: "b", Digest: "d", Message: conclusion, Evidence: evidence}
	}
	full := strings.Join([]string{
		"worker w (self-reported summary, commits c, based on b): edit",
		"reviewer: approved",
		"candidate h",
		"changed files: f.txt",
		"check 0 passed (go test ./...)",
	}, "\n")
	if ev, ok := publishDeliveryEvidence(rec, mk(full)); !ok || ev != strings.Join([]string{
		"worker w (self-reported summary, commits c, based on b): edit",
		"candidate h",
		"changed files: f.txt",
		"check 0 passed (go test ./...)",
	}, "\n") {
		t.Fatalf("exact shape must strip only the conclusion line: %q %v", ev, ok)
	}
	// A multi-line conclusion is recognized only as the whole adjacent
	// segment of exactly its own lines.
	multi := p.Review{Decision: "approve", Head: "h", Base: "b", Digest: "d",
		Message: "approved\nsecond line", Evidence: "own facts"}
	multiEvidence := strings.Join([]string{
		"worker w: edit",
		"reviewer: approved",
		"second line",
		"candidate h",
		"changed files: f.txt",
		"checks: none configured",
	}, "\n")
	if ev, ok := publishDeliveryEvidence(multi, mk(multiEvidence)); !ok || ev != strings.Join([]string{
		"worker w: edit",
		"candidate h",
		"changed files: f.txt",
		"checks: none configured",
	}, "\n") {
		t.Fatalf("multi-line conclusion must strip the whole segment: %q %v", ev, ok)
	}
	// The identical producer shape without a checks block is not recognized:
	// the checks block is part of the generated structure.
	noChecks := strings.Join([]string{
		"worker w (self-reported summary, commits c, based on b): edit",
		"reviewer: approved",
		"candidate h",
		"changed files: f.txt",
	}, "\n")
	// Identical evidence on both sides is not the publish shape; the exact
	// text match in handoffRound handles it.
	if _, ok := publishDeliveryEvidence(rec, mk("own facts")); ok {
		t.Fatal("record-shaped evidence must not be reported as publish-generated")
	}
	for name, evidence := range map[string]string{
		"no conclusion segment":                 "worker w: edit\ncandidate h\nchanged files: f.txt\ncheck 0 passed (go test ./...)",
		"conclusion twice":                      full + "\nreviewer: approved",
		"no candidate line":                     "worker w: edit\nreviewer: approved\nchanged files: f.txt\ncheck 0 passed (go test ./...)",
		"no changed-files line":                 "worker w: edit\nreviewer: approved\ncandidate h\ncheck 0 passed (go test ./...)",
		"no checks line":                        noChecks,
		"candidate before reviewer":             "worker w: edit\ncandidate h\nreviewer: approved\nchanged files: f.txt\ncheck 0 passed (go test ./...)",
		"changed files before candidate":        "worker w: edit\nreviewer: approved\nchanged files: f.txt\ncandidate h\ncheck 0 passed (go test ./...)",
		"line between conclusion and candidate": "worker w: edit\nreviewer: approved\nnote: something else\ncandidate h\nchanged files: f.txt\ncheck 0 passed (go test ./...)",
		"checks not the producer start":         "worker w: edit\nreviewer: approved\ncandidate h\nchanged files: f.txt\ncheck 1 passed (go test ./...)",
		"other candidate named":                 "worker w: edit\nreviewer: approved\ncandidate x\nchanged files: f.txt\ncheck 0 passed (go test ./...)",
		"candidate line twice":                  "worker w: edit\nreviewer: approved\ncandidate h\nchanged files: f.txt\ncheck 0 passed (go test ./...)\ncandidate h",
		"conclusion not a line":                 "worker w: edit\nreviewer: approved extra\ncandidate h\nchanged files: f.txt\ncheck 0 passed (go test ./...)",
		"empty evidence":                        "",
		"conclusion only":                       "reviewer: approved",
	} {
		if _, ok := publishDeliveryEvidence(rec, mk(evidence)); ok {
			t.Fatalf("%s must not be recognized as the publish shape", name)
		}
	}
	if _, ok := publishDeliveryEvidence(rec, nil); ok {
		t.Fatal("no handoff never matches")
	}
	if _, ok := publishDeliveryEvidence(p.Review{Message: ""}, mk(full)); ok {
		t.Fatal("an empty conclusion never establishes the generated shape")
	}
}
