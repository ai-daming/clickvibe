package team

import (
	"os"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A hosted-CI failure bound to the recovery candidate must reach the
// actual Lead startup before the old approval re-delivers the same
// failing commit: the Team refuses the recovery reuse, the Lead works
// from the ordinary flow, and the prompt carries the bound diagnosis
// (#988). An old Server that could not gate this at dispatch cannot turn
// the recovery block into a silent re-publication here either.
func TestCIFailureBlocksRecoveryReuseAndReachesLead(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed candidate", map[string]string{"feature.txt": "reviewed\n"})
	job.Rounds = []p.Review{recoveryApproval(t, &job, cand, base)}
	job.Recovery = &p.DeliveryRecovery{Head: cand}
	job.Handoff = &p.Handoff{
		Reason: "hosted checks: ci/go completed unsuccessfully", Digest: job.Digest,
		Head: cand, Base: base, Decision: "approve", Message: "reviewed the unchanged candidate",
		CI: &p.CIDiagnosis{
			Head: cand,
			Failed: []p.CIFailure{{
				Job:   "ci/go",
				Cause: "completed unsuccessfully",
				Log:   "exit code 1\ncannot find package",
			}},
		},
	}
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"ci failed, repair first"}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	assertAsked(t, sink.memSink, res, err, "ci failed, repair first")
	if hasPublish(sink.memSink) {
		t.Fatalf("the failed candidate was re-delivered by the old approval: %v", sink.kinds())
	}
	if n := modelTurns(sink.memSink, "review"); n != 0 {
		t.Fatalf("recovery reuse must not reach any reviewer: %d reviewer sessions", n)
	}
	if !sink.hasEvent("note", "hosted CI failed on this exact candidate") {
		t.Fatalf("the Lead was not told why the recovery was refused: %v", sink.kinds())
	}
	in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Hosted CI failed on candidate " + cand, "ci/go", "cannot find package"} {
		if !strings.Contains(string(in1), want) {
			t.Fatalf("the Lead startup must carry %q: %s", want, in1)
		}
	}
}

// A legacy payload can carry the archived ready receipt and the pending
// hosted-CI failure of the same candidate in one handoff. The direct
// ResumeEvidence fast path must not re-publish the failing commit: the
// receipt is skipped, the Lead starts on the bound diagnosis through the
// ordinary flow — both when the diagnosis names the candidate itself and
// when a queue derivation ties the synthesized diagnosis to the reviewed
// origin (#988).
func TestReceiptFastPathSkipsPendingCIFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handoff func(cand, synth, base, digest string) *p.Handoff
	}{
		{"direct", func(cand, _, base, digest string) *p.Handoff {
			return &p.Handoff{Reason: "hosted checks: ci/go completed unsuccessfully", Digest: digest,
				Head: cand, Base: base, Decision: "approve", Message: "reviewed the unchanged candidate",
				CI: &p.CIDiagnosis{Head: cand, Failed: []p.CIFailure{{Job: "ci/go", Cause: "completed unsuccessfully", Log: "exit code 1"}}}}
		}},
		{"queue-derived", func(cand, synth, base, digest string) *p.Handoff {
			return &p.Handoff{Reason: "hosted checks: ci/go completed unsuccessfully", Digest: digest,
				Head: cand, Base: base, Decision: "approve", Message: "reviewed the unchanged candidate",
				Queue: &p.QueueDerivation{Origin: cand, Synth: synth, OriginBase: base, SynthBase: base},
				CI:    &p.CIDiagnosis{Head: synth, Failed: []p.CIFailure{{Job: "ci/go", Cause: "completed unsuccessfully"}}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, bin, dir := progressTeamFixture(t)
			base := headSHA(t, repo)
			job := reclaimJob(repo, base)
			cand := commitFiles(t, repo, base, "reviewed candidate", map[string]string{"feature.txt": "reviewed\n"})
			synth := commitFiles(t, repo, base, "synthesized candidate", map[string]string{"feature.txt": "reviewed\n"})
			job.Head = cand
			job.Rounds = []p.Review{recoveryApproval(t, &job, cand, base)}
			job.ResumeEvidence = "archived delivery evidence"
			job.Handoff = tc.handoff(cand, synth, base, job.Digest)
			job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
				Start: base, Base: base, Candidate: cand, Digest: job.Digest,
			})
			lead := fakeModelIn(t, bin, "lead", "", []string{
				`{"name":"cv_needs_input","arguments":{"summary":"ci failed, repair first"}}`,
			})
			res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
			assertAsked(t, sink.memSink, res, err, "ci failed, repair first")
			if hasPublish(sink.memSink) {
				t.Fatalf("the receipt re-published the failed candidate: %v", sink.kinds())
			}
			if n := modelTurns(sink.memSink, "review"); n != 0 {
				t.Fatalf("the receipt must not run any review round: %d reviewer sessions", n)
			}
			in1, err := os.ReadFile(lead[0] + ".lines.in-1.md")
			if err != nil {
				t.Fatal(err)
			}
			// The diagnosis is presented bound to the SHA the checks
			// actually ran on — the synthesized head in the queue-derived
			// legacy payload, never a rewritten origin.
			shown := cand
			if tc.name == "queue-derived" {
				shown = synth
			}
			for _, want := range []string{"Hosted CI failed on candidate " + shown, "ci/go"} {
				if !strings.Contains(string(in1), want) {
					t.Fatalf("the Lead startup must carry %q: %s", want, in1)
				}
			}
		})
	}
}
