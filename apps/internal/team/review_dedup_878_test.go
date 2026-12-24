package team

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestReviewInputDedupAcrossRounds (#878): the same multi-round history
// feeds the Reviewer, the Lead and the reworking Worker. The latest
// conclusion must not be expanded twice — once as the history's newest
// round and once as a separate previous-review restatement — and a
// finding's detail and basis must render only where the round that judged
// them is rendered. The tracker still lists every open item's state, the
// consult boundary stays explicit, each round keeps its candidate, issue
// version, decision and basis, the worker keeps the latest finding, and
// the unresolved-finding gate still blocks an approval that ignores it.
func TestReviewInputDedupAcrossRounds(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/dedup-878"
	j.Digest = p.Digest(j.Issue)
	j.Rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: "export must stream before we can ship", Head: "cafe000", Base: j.Base, Digest: "digest1111",
			Reviewer: "builtin", Guidance: "aa110001",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows", Detail: "trigger: 10k rows over a slow client", Basis: "reproduced with the 10k fixture", Status: "open"}}},
		{Round: 2, Decision: "wait", Message: "need the perf numbers for the streamed path", Head: "cafe000", Base: j.Base, Digest: "digest1111",
			Reviewer: "qa-eye", Guidance: "bb220002",
			Findings: []p.Finding{{ID: "F2", Severity: "gap", Title: "no perf evidence", Detail: "the run log was never attached", Basis: "no artifact names a measured throughput"}}},
		{Round: 3, Decision: "changes", Kind: "consult", Member: "peer", Reviewer: "peer", Guidance: "g", Head: "cafe000", Base: j.Base, Digest: "digest1111",
			Findings: []p.Finding{{ID: "F3", Severity: "blocker", Title: "naming drifts from the glossary", Detail: "the consult opinion never gates delivery"}}},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"rework the findings"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_done","arguments":{"summary":"reworked"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"still not streaming","findings":[{"id":"F1","severity":"blocker","title":"export drops rows","status":"open"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"streaming added and perf run attached","findings":[{"id":"F1","severity":"blocker","title":"export drops rows","status":"resolved","basis":"streamed the 10k fixture"},{"id":"F2","severity":"gap","title":"no perf evidence","status":"resolved","basis":"perf log attached to the artifacts"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the resolving approval must publish: %+v %v", r, sink.kinds())
	}
	// The gate is unchanged: an approval that ignores the open tracked
	// findings is still refused, and the changes round consumes a real
	// rework before the resolving approval publishes.
	rec := rounds(sink)
	if len(rec) != 2 || rec[0].Round != 4 || rec[0].Decision != "changes" || rec[1].Round != 5 {
		t.Fatalf("the rework round and the resolving round continue the history: %+v", rec)
	}

	in := reviewerInput(t, review[0], 2)

	// The latest conclusion is not restated as a separate previous-review
	// section: it lives once, in the history's newest round.
	if strings.Contains(in, "# Previous review") {
		t.Fatalf("the latest conclusion must not be duplicated as a previous review: %s", in)
	}
	if n := strings.Count(in, "need the perf numbers for the streamed path"); n != 1 {
		t.Fatalf("the latest conclusion body must appear exactly once: %d times\n%s", n, in)
	}

	// Each finding's detail and basis render only inside the round that
	// judged it; the tracker lists state, not the same body again.
	for _, body := range []string{"trigger: 10k rows over a slow client", "reproduced with the 10k fixture", "the run log was never attached", "the consult opinion never gates delivery"} {
		if n := strings.Count(in, body); n != 1 {
			t.Fatalf("finding body %q must render exactly once: %d times\n%s", body, n, in)
		}
	}

	// The tracker section still names every open item and points at the
	// history for the basis; consult findings stay separated and never gate.
	_, findings, _ := strings.Cut(in, "# Previous findings")
	formal, advisory, ok := strings.Cut(findings, "Advisory findings")
	if !ok || !strings.Contains(formal, "F1 (blocker, open)") || !strings.Contains(formal, "F2") || strings.Contains(formal, "F3") {
		t.Fatalf("the formal tracker must list the open items' state: %s", findings)
	}
	if !strings.Contains(formal, "review history above") {
		t.Fatalf("the tracker must point at the history for detail and basis: %s", findings)
	}
	if !strings.Contains(advisory, "F3") || !strings.Contains(advisory, "never gate approvals or delivery") {
		t.Fatalf("the consult boundary must stay explicit: %s", findings)
	}

	// The history keeps every round's program-bound facts: candidate, issue
	// version, decision, reviewer and per-finding basis.
	for _, want := range []string{"Round 1 — changes", "Round 2 — wait", "Round 3 — changes [consult] by member peer as peer", "issue version digest1", "basis: reproduced with the 10k fixture", "cafe000"} {
		if !strings.Contains(in, want) {
			t.Fatalf("the history must keep the round's basis: missing %q in %s", want, in)
		}
	}

	// The Lead reads the same history without a duplicated restatement of
	// the last conclusion either.
	inLead := reviewerInput(t, lead[0], 2)
	if strings.Contains(inLead, "# Previous review") {
		t.Fatalf("the lead input must not duplicate the last conclusion: %s", inLead)
	}
	for _, want := range []string{"Round 1 — changes", "Round 2 — wait", "Round 3 — changes [consult]", "export must stream before we can ship", "need the perf numbers for the streamed path"} {
		if !strings.Contains(inLead, want) {
			t.Fatalf("the lead must keep every round's conclusion and basis: missing %q in %s", want, inLead)
		}
	}

	// The reworking worker keeps the latest finding and its detail, since
	// the worker sees no history.
	inw := workerInput(t, worker[0], 2)
	if !strings.Contains(inw, "Latest review finding") || !strings.Contains(inw, "export drops rows") || !strings.Contains(inw, "trigger: 10k rows over a slow client") {
		t.Fatalf("the worker must keep the open finding with its detail: %s", inw)
	}
}
