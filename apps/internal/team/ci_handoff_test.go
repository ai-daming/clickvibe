package team

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A hosted-CI failure diagnosis travels in the handoff and reaches the
// Lead and the Reviewer as machine evidence bound to its exact candidate;
// workers never see it.
func TestCIFailureDiagnosisReachesLeadAndReviewer(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ci-diag-render"
	j.Digest = "digest-current"
	j.Handoff = &p.Handoff{
		Reason: "hosted checks: ci/go completed unsuccessfully", Digest: "digest-old",
		Title: "add feature", Body: "the round was judged against this body",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		Message: "looked good then", Evidence: "e2e passed then", Summary: "delivered once",
		CI: &p.CIDiagnosis{
			Head: "c0ffee1",
			Failed: []p.CIFailure{{
				Job:   "ci/go",
				Cause: "completed unsuccessfully",
				Log:   "exit code 1\ncannot find package",
			}},
			Note: "annotations unreadable: rate limited",
		},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `
grep -q "Hosted CI failed" "$d.in-1.md" && exit 8
echo change > f.txt`, []string{`{"name":"cv_done","arguments":{"summary":"edited"}}`})
	reviewer := fakeModelIn(t, bin, "review", `
grep -q "Hosted CI failed" "$d.in-1.md" || exit 9
grep -q "ci/go" "$d.in-1.md" || exit 10`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || r.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, r)
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# Previous round", "Hosted CI failed", "c0ffee1", "ci/go",
		"cannot find package", "completed unsuccessfully", "annotations unreadable", "does not consume a review round"} {
		if !strings.Contains(string(in1), want) {
			t.Fatalf("lead handover must carry %q: %s", want, in1)
		}
	}
	reviewInput := readMemberInput(t, reviewer[0]+".lines.in-1.md")
	for _, want := range []string{"Hosted CI failed", "c0ffee1", "ci/go", "cannot find package"} {
		if !strings.Contains(reviewInput, want) {
			t.Fatalf("reviewer must see the bound diagnosis: %s", reviewInput)
		}
	}
	// The reviewer judges the candidate; the CI evidence never tells the
	// reviewer to fix or resubmit anything.
	for _, banned := range []string{"Fix the failing code", "resubmit"} {
		if strings.Contains(reviewInput, banned) {
			t.Fatalf("reviewer must not receive repair instructions (%q): %s", banned, reviewInput)
		}
	}
}

// A diagnosis naming another head than the handoff's own candidate — the
// reviewed head, or under a queue derivation the synthesized one — is
// stale evidence and is presented to nobody.
func TestCIFailureDiagnosisHeadMismatchIsNotPresented(t *testing.T) {
	for name, ci := range map[string]*p.CIDiagnosis{
		"head does not match the reviewed candidate": {Head: "deadbeef", Failed: []p.CIFailure{{Job: "ci/go", Cause: "failed"}}},
		"head is empty": {Head: "", Failed: []p.CIFailure{{Job: "ci/go", Cause: "failed"}}},
	} {
		t.Run(name, func(t *testing.T) {
			repo, bin, dir := parallelFixture(t)
			j := baseJob(repo)
			j.Base = headSHA(t, repo)
			j.Branch = "clickvibe/ci-diag-mismatch"
			j.Digest = "digest-current"
			j.Handoff = &p.Handoff{
				Reason: "hosted checks: ci/go completed unsuccessfully", Digest: "digest-old",
				Head: "c0ffee1", Base: "base0000", Decision: "approve",
				CI: ci,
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
			if strings.Contains(string(in1), "Hosted CI failed") {
				t.Fatalf("a mismatched diagnosis must not be presented to the lead: %s", in1)
			}
			if !strings.Contains(string(in1), "c0ffee1") {
				t.Fatalf("the handoff itself must still reach the lead: %s", in1)
			}
		})
	}
}

// With a queue derivation the diagnosis names the synthesized candidate,
// and the prompt says so, so the Lead never mistakes the synthesis's CI
// for the reviewed candidate's.
func TestCIFailureDiagnosisNamesSynthUnderQueueDerivation(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/ci-diag-queue"
	j.Digest = "digest-current"
	j.Handoff = &p.Handoff{
		Reason: "hosted checks: ci/go completed unsuccessfully", Digest: "digest-old",
		Head: "c0ffee1", Base: "base0000", Decision: "approve",
		CI:    &p.CIDiagnosis{Head: "5ynth000", Failed: []p.CIFailure{{Job: "ci/go", Cause: "completed unsuccessfully"}}},
		Queue: &p.QueueDerivation{Origin: "c0ffee1", OriginBase: "base0000", Synth: "5ynth000", SynthBase: "base0000"},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"edit"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", "echo change > f.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"edited"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	if _, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink); err != nil {
		t.Fatalf("Run: %v", err)
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(in1), "Hosted CI failed on candidate 5ynth000") {
		t.Fatalf("the diagnosis must name its own candidate: %s", in1)
	}
	if !strings.Contains(string(in1), "mechanically synthesized") {
		t.Fatalf("the queue derivation must be stated for the diagnosis: %s", in1)
	}
}
