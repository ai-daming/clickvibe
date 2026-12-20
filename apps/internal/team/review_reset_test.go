package team

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The design-reset flows on the Team side: a reviewer raises a reset
// finding, the Lead opens or maintains the systematic rework with its own
// record, and only a formal review settles the reset — the complete
// candidate's delivery review, or a formally delegated specialist recheck
// with this round's basis. A consult, a partial object pass and the Lead
// never lift one, and a settlement bound to an older candidate or issue
// version comes back to the next reviewer under its original ID.

// TestResetBlocksDeliveryUntilFormalReviewSettles: the reviewer raises the
// systemic defect as a reset finding; the delivery is blocked with the
// finding named; the Lead records the design reset with its trigger reason,
// scope and progress and re-organizes the rework — the reworking Worker sees
// the reset finding in its own context. An approval that ignores the open
// reset is refused to the reviewer, and the complete-candidate delivery
// review settles it with this round's basis and publishes.
func TestResetBlocksDeliveryUntilFormalReviewSettles(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "reset-digest-1"
	j.Branch = "clickvibe/reset-blocks"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add the retry feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first review"}}`,
		// The Lead can never settle a reset in its own record: the refusal
		// reaches the model at the tool boundary.
		`{"name":"cv_reset","arguments":{"summary":"declaring it fixed","findings":[{"id":"F1","severity":"reset","title":"retry contradicts idempotency","status":"resolved","basis":"by decree"}]}}`,
		`{"name":"cv_reset","arguments":{"summary":"the retry rule fails on web and API with their own backoff; rework covers both; progress: shared layer planned","findings":[{"id":"F1","severity":"reset","title":"retry contradicts idempotency"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"rework: one shared retry layer for every entry point"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"rework review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `if [ "$n" = 1 ]; then echo x > f.txt
else grep -q fix f.txt || echo fix >> f.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_done","arguments":{"summary":"shared retry layer in place"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"the retry rule is wrong across every entry point","findings":[{"severity":"reset","title":"retry policy contradicts idempotency","detail":"web, API and job runner each retry with their own backoff"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"looks fine to me"}}`,
		`{"name":"cv_approve","arguments":{"summary":"systematic rework verified on the new candidate","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"resolved","basis":"every entry point now goes through the shared retry layer; re-ran the retry test on this candidate"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the settling delivery review must publish: %+v %v", r, sink.kinds())
	}
	// The changes decision blocks the delivery with the reset finding named.
	if !sink.hasEvent("note", "unresolved findings F1") {
		t.Fatal("the delivery must be blocked with the reset finding named", sink.kinds())
	}
	// The Lead's own record can never settle the reset; the refusal reaches
	// the Lead at the tool boundary, so the record below is the valid one.
	if !sink.hasEvent("tool_error", "never settles") {
		t.Fatal("a design reset record that declares the reset settled must be refused to the Lead", sink.kinds())
	}
	// The unaddressed approval is refused to the reviewer.
	if !sink.hasEvent("tool_error", "unresolved") {
		t.Fatal("an approval over an open reset must be refused to the reviewer", sink.kinds())
	}
	// The Lead's reset prompt carries the open reset finding, and the review
	// history shows the Lead's reset record as what it is.
	in5 := reviewerInput(t, lead[0], 5)
	if !strings.Contains(in5, "# Design resets") || !strings.Contains(in5, "F1") {
		t.Fatalf("the lead must see the open design reset it organizes around: %s", in5)
	}
	if !strings.Contains(in5, "design reset by the Lead") {
		t.Fatalf("the lead's review history must render the reset record: %s", in5)
	}
	// The reworking Worker sees the reset finding in its own context.
	inW := reviewerInput(t, worker[0], 2)
	if !strings.Contains(inW, "Open tracked findings") || !strings.Contains(inW, "F1") {
		t.Fatalf("the reworking worker must see the reset finding: %s", inW)
	}
	// The re-review sees the tracked reset finding before judging it.
	in2 := reviewerInput(t, review[0], 2)
	if !strings.Contains(in2, "F1") || !strings.Contains(in2, "reset") || !strings.Contains(in2, "design reset by the Lead") {
		t.Fatalf("the reviewer must see the reset finding and the Lead's record: %s", in2)
	}
	rec := rounds(sink)
	if len(rec) != 3 {
		t.Fatalf("changes, the Lead's reset record and the settling approval are recorded: %+v", rec)
	}
	if rec[0].Decision != "changes" || rec[0].Findings[0].Severity != "reset" || rec[0].Findings[0].ID != "F1" {
		t.Fatalf("the systemic defect enters the tracker as a reset finding: %+v", rec[0])
	}
	rr := rec[1]
	if rr.Decision != p.DecisionReset || rr.Member != "lead" || rr.Round != 2 || rr.Head == "" || rr.Base != j.Base || rr.Digest != j.Digest {
		t.Fatalf("the Lead's reset record binds the real candidate, baseline and issue version: %+v", rr)
	}
	if len(rr.Findings) != 1 || rr.Findings[0].ID != "F1" || rr.Findings[0].Status != p.StatusOpen {
		t.Fatalf("the reset record states the reset finding open: %+v", rr.Findings)
	}
	if rec[2].Decision != "approve" || rec[2].Findings[0].Status != p.StatusResolved || rec[2].Findings[0].Basis == "" {
		t.Fatalf("the delivery review settles the reset with its basis: %+v", rec[2])
	}
	if r.Review.Round != 3 {
		t.Fatalf("the delivery carries the settling round: %+v", r.Review)
	}
	if n := modelTurns(&sink.memSink, "review"); n != 3 {
		t.Fatalf("the reviewer must restate the reset before approving: %d sessions", n)
	}
}

// TestResetNotSettleableByConsult: a consult conclusion is advisory — it can
// never lift the reset. The refusal reaches the consult at the tool
// boundary; its plain opinion is recorded but gates nothing, and only the
// independent delivery review settles the reset and publishes.
func TestResetNotSettleableByConsult(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "reset-consult-digest-1"
	j.Branch = "clickvibe/reset-consult"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add the retry feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first review"}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"peer","kind":"consult","specialist":"peerdef","scope":"general design advice"}],"summary":"a second opinion"}}`,
		`{"name":"cv_review","arguments":{"summary":"delivery review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	peer := fakeModelIn(t, bin, "peer", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"I think it is fine","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"resolved","basis":"my own read"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"advisory: the design could centralize retries"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"the retry rule is wrong across every entry point","findings":[{"severity":"reset","title":"retry policy contradicts idempotency"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"looks fine to me"}}`,
		`{"name":"cv_approve","arguments":{"summary":"the shared retry layer is verified on this candidate","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"resolved","basis":"re-ran the retry test on this candidate"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30,
		Specialists: []p.Specialist{{ID: "peerdef", Name: "Peer consult", Description: "design peer", Model: peer}}}
	r := runOK(t, t.Context(), j, models, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the settling delivery review must publish: %+v %v", r, sink.kinds())
	}
	if !sink.hasEvent("tool_error", "consult") {
		t.Fatal("a consult conclusion that claims the reset settled must be refused at the tool boundary", sink.kinds())
	}
	if !sink.hasEvent("note", "no complete-candidate reviewer") {
		t.Fatal("the consult-only roster returns to the lead without a delivery", sink.kinds())
	}
	if !sink.hasEvent("tool_error", "unresolved") {
		t.Fatal("the delivery approval must still answer the open reset", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 4 {
		t.Fatalf("changes, invitation, consult opinion and settling approval: %+v", rec)
	}
	if rec[1].Decision != p.DecisionInvite || len(rec[1].Assignments) != 1 || rec[1].Assignments[0].Kind != p.KindConsult {
		t.Fatalf("the consult batch is one atomic invitation: %+v", rec[1])
	}
	if rec[2].Kind != p.KindConsult || rec[2].Decision != "approve" || len(rec[2].Findings) != 0 {
		t.Fatalf("the consult opinion is recorded without the reset verdict it cannot state: %+v", rec[2])
	}
	if rec[3].Decision != "approve" || rec[3].Kind != "" || rec[3].Findings[0].Status != p.StatusResolved {
		t.Fatalf("the delivery review settles the reset: %+v", rec[3])
	}
}

// TestResetSpecialistDelegatedRecheckSettles: the Lead opens the reset and
// delegates a formal specialist recheck with a declared scope. The
// specialist's settlement is refused at the tool boundary until it states
// the scope this recheck actually covered; with it, the settlement stands,
// and the independent delivery review publishes on top of it.
func TestResetSpecialistDelegatedRecheckSettles(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "reset-specialist-digest-1"
	j.Branch = "clickvibe/reset-specialist"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add the retry feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first review"}}`,
		`{"name":"cv_reset","arguments":{"summary":"the retry rule fails on web and API with their own backoff; rework covers both","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sp","kind":"specialist","specialist":"recheck","scope":"retry semantics"}],"summary":"formal recheck of the reworked retry semantics"}}`,
		`{"name":"cv_review","arguments":{"summary":"delivery review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	sp := fakeModelIn(t, bin, "sp", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"rechecked","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"resolved","basis":"shared layer verified"}]}}`,
		`{"name":"cv_approve","arguments":{"scope":"re-checked the retry rule across every entry point","summary":"rechecked","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"resolved","basis":"every entry point goes through the shared retry layer; re-ran the retry test"}]}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"the retry rule is wrong across every entry point","findings":[{"severity":"reset","title":"retry policy contradicts idempotency"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"looks fine to me"}}`,
		`{"name":"cv_approve","arguments":{"summary":"delivery confirmed"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30,
		Specialists: []p.Specialist{{ID: "recheck", Name: "Retry recheck", Description: "retry semantics", Model: sp}}}
	r := runOK(t, t.Context(), j, models, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the delivery review publishes on the settled reset: %+v %v", r, sink.kinds())
	}
	if !sink.hasEvent("tool_error", "scope") {
		t.Fatal("a delegated specialist must state the scope this recheck covered to settle the reset", sink.kinds())
	}
	if !sink.hasEvent("note", "no complete-candidate reviewer") {
		t.Fatal("the specialist-only roster runs no delivery", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 5 {
		t.Fatalf("changes, reset record, invitation, specialist settlement and delivery approval: %+v", rec)
	}
	if rec[1].Decision != p.DecisionReset || rec[1].Member != "lead" {
		t.Fatalf("the Lead's reset record stands: %+v", rec[1])
	}
	spRec := rec[3]
	if spRec.Kind != p.KindSpecialist || spRec.Assigned != "retry semantics" || !strings.Contains(spRec.Scope, "retry") {
		t.Fatalf("the settlement carries the delegation and the covered scope: %+v", spRec)
	}
	if spRec.Findings[0].ID != "F1" || spRec.Findings[0].Status != p.StatusResolved || spRec.Findings[0].Basis == "" {
		t.Fatalf("the specialist settles the reset with its basis: %+v", spRec.Findings)
	}
	if rec[4].Decision != "approve" || r.Review.Round != 5 {
		t.Fatalf("the delivery review publishes on top of the settlement: %+v %+v", rec[4], r.Review)
	}
}

// TestResetStaleSettlementRequiresFreshBasis: a settlement binds the
// candidate it judged. When further work produces a new candidate, the old
// settlement no longer applies: the delivery is blocked naming the reset,
// the next reviewer sees the expired settlement under its original ID and
// must settle it again with this round's basis before anything publishes.
func TestResetStaleSettlementRequiresFreshBasis(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "reset-stale-digest-1"
	j.Branch = "clickvibe/reset-stale"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add the retry feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first review"}}`,
		`{"name":"cv_review","arguments":{"summary":"second review"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"fix the boundary check"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"rework review"}}`,
		`{"name":"cv_review","arguments":{"summary":"review again after the stale settlement"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `if [ "$n" = 1 ]; then echo x > f.txt
else grep -q boundary f.txt || echo boundary >> f.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_done","arguments":{"summary":"boundary check added"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"the retry rule is wrong across every entry point","findings":[{"severity":"reset","title":"retry policy contradicts idempotency"}]}}`,
		`{"name":"cv_changes","arguments":{"summary":"the retry layer is shared now, but a new defect remains","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"resolved","basis":"every entry point goes through the shared retry layer on this candidate"},{"severity":"blocker","title":"negative input crosses the boundary"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"the boundary holds","findings":[{"id":"F2","severity":"blocker","title":"negative input crosses the boundary","status":"resolved","basis":"the boundary check rejects negative input; verified in the worktree"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"re-checked on the new candidate","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"resolved","basis":"re-ran the retry test across every entry point on this candidate"},{"id":"F2","severity":"blocker","title":"negative input crosses the boundary","status":"resolved","basis":"the boundary check still rejects negative input on this candidate"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the fresh settlement must publish: %+v %v", r, sink.kinds())
	}
	// The settlement on the older candidate does not carry: the delivery is
	// blocked with the reset named, not silently covered by the newest
	// approval.
	if !sink.hasEvent("note", "stands unsettled on the candidate being delivered") {
		t.Fatal("a settlement bound to an older candidate must not publish the new one", sink.kinds())
	}
	// The next reviewer sees the expired settlement under its original ID.
	in4 := reviewerInput(t, review[0], 4)
	if !strings.Contains(in4, "Settled resets that no longer apply") || !strings.Contains(in4, "F1") {
		t.Fatalf("the reviewer must see the expired settlement under its original ID: %s", in4)
	}
	rec := rounds(sink)
	if len(rec) != 4 {
		t.Fatalf("the raising round, the settlement round, the superseded approval and the fresh settlement: %+v", rec)
	}
	if rec[1].Findings[0].ID != "F1" || rec[1].Findings[0].Status != p.StatusResolved {
		t.Fatalf("the changes round settles the reset on its own candidate: %+v", rec[1])
	}
	if rec[2].Decision != "approve" || rec[2].Findings[0].ID != "F2" {
		t.Fatalf("the approval on the new candidate answers the open blocker: %+v", rec[2])
	}
	if rec[3].Findings[0].ID != "F1" || rec[3].Findings[0].Basis == "" {
		t.Fatalf("the fresh settlement restates the original ID with this round's basis: %+v", rec[3])
	}
	if r.Review.Round != 4 {
		t.Fatalf("the delivery carries the fresh settling round: %+v", r.Review)
	}
}

// TestResetUnitTwoApprovalsOneResetBlocksThenIndependentOverturn: three
// delivery reviewers judge one invitation — two approve, one returns the
// candidate with a reset finding raised on its own reproduction basis. The
// two approvals cannot deliver past the systemic blocker. The Lead then
// opens the design reset itself — no Git change, an ordinary discussion
// records nothing, and the reviewer-only tools stay refused — and
// re-organizes the rework across two workers. A different, independent
// reviewer overturns the original judgment with facts covering the same
// mechanism's paths; only with every other gate satisfied does the delivery
// publish, and the history keeps the original ID, the raise and the basis.
func TestResetUnitTwoApprovalsOneResetBlocksThenIndependentOverturn(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "reset-unit-digest-1"
	j.Branch = "clickvibe/reset-unit"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add the retry feature","specialist":"wdef"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"r1","specialist":"r1def"},{"id":"r2","specialist":"r2def"},{"id":"r3","specialist":"r3def"}],"summary":"three independent delivery reviewers"}}`,
		`{"name":"cv_talk","arguments":{"to":"w","message":"顺便聊聊：重试规则或许该集中化，你怎么看？"}}`,
		`{"name":"cv_reset","arguments":{"summary":"the retry rule fails on web, API and the runner with their own backoff; the rework covers all three; progress: one shared layer planned","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"the lead cannot approve its own rework"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w2","task":"rework: one shared retry layer","specialist":"w2def"},{"id":"w3","task":"rework: verify the shared paths","specialist":"w3def"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"r4","specialist":"r4def"}],"summary":"independent re-review of the reworked candidate"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	// Each worker runs its own fake script — its own counter, its own stdin
	// files, its own line list — so the concurrent w2 and w3 sessions can
	// never consume each other's calls, and the Lead's cv_talk to the idle w
	// spends only w's own second line, which makes no tool call at all: a
	// discussion reply never delivers.
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		``,
	})
	w2 := fakeModelIn(t, bin, "w2", `grep -q shared f.txt || echo shared-layer >> f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"rework done"}}`,
	})
	w3 := fakeModelIn(t, bin, "w3", `echo verified-entry-points > g.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"rework done"}}`,
	})
	verdict := map[string][2]string{
		"r1": {`test -f f.txt || exit 15`, `{"name":"cv_approve","arguments":{"summary":"no concern from my angle"}}`},
		"r2": {`test -f f.txt || exit 15`, `{"name":"cv_approve","arguments":{"summary":"nothing on my side"}}`},
		"r3": {`test -f f.txt || exit 15`, `{"name":"cv_changes","arguments":{"summary":"the retry rule is wrong across every entry point","findings":[{"severity":"reset","title":"retry policy contradicts idempotency","detail":"web, API and the runner each retry with their own backoff; reproduced on two entries"}]}}`},
		"r4": {`test -f f.txt || exit 15`, `{"name":"cv_approve","arguments":{"summary":"the original judgment does not hold on the reworked candidate","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"overturned","basis":"one shared retry layer now guards web, API and the runner; re-verified all three entry points on this candidate"}]}}`},
	}
	models := p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30,
		Specialists: []p.Specialist{
			{ID: "wdef", Name: "First implementer", Description: "implements the feature", Model: worker},
			{ID: "w2def", Name: "Rework layer", Description: "implements the shared retry layer", Model: w2},
			{ID: "w3def", Name: "Path verifier", Description: "verifies the shared paths", Model: w3},
		}}
	for _, id := range []string{"r1", "r2", "r3", "r4"} {
		pre, line := verdict[id][0], verdict[id][1]
		cmd := fakeModelIn(t, bin, id, pre, []string{line})
		models.Specialists = append(models.Specialists, p.Specialist{ID: id + "def", Name: id + " review", Description: "independent reviewer", Model: cmd})
	}
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, models, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the independent overturn plus the other gates must publish: %+v %v", r, sink.kinds())
	}
	// The unit's two approvals cannot deliver past the third reviewer's
	// reset finding: the block names it.
	if !sink.hasEvent("note", "unresolved findings F1") {
		t.Fatal("two approvals must not deliver past one reviewer's reset finding", sink.kinds())
	}
	// The Lead cannot approve its own rework, and the ordinary talk before
	// the reset recorded nothing.
	if !sink.hasEvent("tool_error", "tool unavailable for this role") {
		t.Fatal("the lead must be refused the reviewer-only approval tool", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 7 {
		t.Fatalf("invitation, three conclusions, the Lead's reset, the re-review invitation and the overturn: %+v", rec)
	}
	if rec[0].Decision != p.DecisionInvite || len(rec[0].Assignments) != 3 {
		t.Fatalf("the three reviewers are one atomic invitation: %+v", rec[0])
	}
	// The reset record sits exactly where cv_reset ran — after the three
	// conclusions, before the re-review invitation; the talk opened no round.
	if rec[4].Decision != p.DecisionReset || rec[4].Member != "lead" || rec[4].Round != 5 {
		t.Fatalf("only cv_reset records a design reset: %+v", rec[4])
	}
	if rec[4].Head != rec[0].Head || rec[4].Base != j.Base || rec[4].Digest != j.Digest {
		t.Fatalf("the reset binds the unchanged candidate without any Git change: %+v", rec[4])
	}
	// The two approvals stand recorded, and the reset finding keeps its
	// original tracker ID across the raise, the Lead's record and the
	// independent overturn.
	approved, raised := 0, ""
	for i := 1; i <= 3; i++ {
		switch {
		case rec[i].Decision == "approve":
			approved++
		case rec[i].Decision == "changes":
			raised = rec[i].Member
			if rec[i].Findings[0].ID != "F1" || rec[i].Findings[0].Severity != p.SeverityReset || rec[i].Findings[0].Detail == "" {
				t.Fatalf("the reset finding enters the tracker with its own basis: %+v", rec[i])
			}
		}
	}
	if approved != 2 || raised == "" {
		t.Fatalf("two approvals and one grounded reset in one unit: %+v", rec[1:4])
	}
	if rec[6].Member == raised || rec[6].Member != "r4" || rec[6].Decision != "approve" || rec[6].Invite != rec[5].Round {
		t.Fatalf("a different, independent reviewer answers the re-review invitation: %+v %+v", rec[5], rec[6])
	}
	ov := rec[6].Findings[0]
	if ov.ID != "F1" || ov.Status != p.StatusOverturned || !strings.Contains(ov.Basis, "entry point") {
		t.Fatalf("the overturn keeps the original ID and names the same mechanism's paths: %+v", ov)
	}
	if r.Review.Round != 7 {
		t.Fatalf("the delivery carries the overturning round once every gate holds: %+v", r.Review)
	}
	// The Lead saw the open reset before opening its own record, and the
	// reset record in its history afterwards.
	in3 := reviewerInput(t, lead[0], 3)
	if !strings.Contains(in3, "# Design resets") || !strings.Contains(in3, "F1") {
		t.Fatalf("the lead must see the open reset it organizes around: %s", in3)
	}
	in5 := reviewerInput(t, lead[0], 5)
	if !strings.Contains(in5, "design reset by the Lead") || !strings.Contains(in5, "one shared layer planned") {
		t.Fatalf("the lead's history must render its reset record with the trigger: %s", in5)
	}
	// The independent re-reviewer judges the full history: the reset finding
	// under its original ID and the Lead's record.
	in4 := reviewerInput(t, bin+"/r4", 1)
	if !strings.Contains(in4, "F1") || !strings.Contains(in4, "design reset by the Lead") {
		t.Fatalf("the independent reviewer must see the reset and the Lead's record: %s", in4)
	}
}

// TestResetLeadOpensNewFindingBeforeAnyCommit: the Lead opens the design
// reset itself, as the run's first action and before any Git change: the
// record binds the unchanged starting head and fabricates no commit, the
// program assigns the new reset finding its tracker ID, and the rework can
// keep adjusting the division by that original ID — the Lead restates F1
// with fresh progress, hands verification to another member who sees the
// finding under the same ID, and a formal review settles F1 on the reworked
// candidate.
func TestResetLeadOpensNewFindingBeforeAnyCommit(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "reset-lead-new-digest-1"
	j.Branch = "clickvibe/reset-lead-new"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		// No assignment, no integration, no commit: only the reset record.
		`{"name":"cv_reset","arguments":{"summary":"opened: the retry rule fails on web and API with their own backoff; rework planned","findings":[{"severity":"reset","title":"retry policy contradicts idempotency"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"rework: one shared retry layer for every entry point"}]}}`,
		`{"name":"cv_reset","arguments":{"summary":"progress: the shared retry layer is built; verification of every entry point comes next","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"v","task":"verify the shared retry paths on every entry point","specialist":"vdef"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"delivery review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `grep -q shared f.txt || echo shared-layer >> f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"shared layer in place"}}`,
	})
	verifier := fakeModelIn(t, bin, "v", `echo "verified: web, api, runner" > h.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"entry points verified"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"the shared retry layer covers every entry point on this candidate","findings":[{"id":"F1","severity":"reset","title":"retry policy contradicts idempotency","status":"resolved","basis":"re-ran the retry test across web, API and the runner on this candidate"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30,
		Specialists: []p.Specialist{{ID: "vdef", Name: "Path verifier", Description: "verifies the shared paths", Model: verifier}}}
	r := runOK(t, t.Context(), j, models, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the settling delivery review must publish: %+v %v", r, sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 3 {
		t.Fatalf("the Lead's reset, its progress restatement and the settling approval are recorded: %+v", rec)
	}
	open := rec[0]
	if open.Decision != p.DecisionReset || open.Member != "lead" || open.Round != 1 {
		t.Fatalf("the Lead's record opens the reset as round 1: %+v", open)
	}
	// Opened before any work exists: the record binds exactly the starting
	// head the run started from — no candidate, no fabricated commit.
	if open.Head != j.Base || open.Base != j.Base || open.Digest != j.Digest {
		t.Fatalf("the reset binds the unchanged starting head and fabricates no commit: %+v", open)
	}
	if len(open.Findings) != 1 || open.Findings[0].ID != "F1" || open.Findings[0].Status != p.StatusOpen {
		t.Fatalf("the program assigns the new reset finding its tracker ID: %+v", open.Findings)
	}
	if rec[1].Round != 2 || rec[1].Decision != p.DecisionReset || rec[1].Findings[0].ID != "F1" || rec[1].Findings[0].Status != p.StatusOpen {
		t.Fatalf("the progress restatement carries the original ID and keeps it open: %+v", rec[1])
	}
	// The rework and the verification handoff both see the finding under its
	// original ID.
	inW := reviewerInput(t, worker[0], 1)
	if !strings.Contains(inW, "Open tracked findings") || !strings.Contains(inW, "F1") {
		t.Fatalf("the reworking worker must see the reset finding: %s", inW)
	}
	inV := reviewerInput(t, verifier[0], 1)
	if !strings.Contains(inV, "F1") || !strings.Contains(inV, "verify the shared retry paths on every entry point") {
		t.Fatalf("the verification handoff must carry the finding by its original ID and its own task: %s", inV)
	}
	if rec[2].Decision != "approve" || rec[2].Findings[0].ID != "F1" || rec[2].Findings[0].Status != p.StatusResolved || rec[2].Findings[0].Basis == "" {
		t.Fatalf("the formal review settles the reset by its original ID with basis: %+v", rec[2])
	}
	if r.Review.Round != 3 {
		t.Fatalf("the delivery carries the settling round: %+v", r.Review)
	}
}

// TestResetStatusNamesRecordOnlyWhenOwned: the standing view always shows
// the open reset and its delivery block; the design-reset record is named
// only to a Lead that owns cv_reset, so a narrowed allowlist is never told
// the tool is available.
func TestResetStatusNamesRecordOnlyWhenOwned(t *testing.T) {
	tm := &team{}
	tm.rounds = []p.Review{{
		Decision: p.DecisionReset, Round: 1, Message: "opened", Member: "lead",
		Head: "c1", Base: "b1", Digest: "d1",
		Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Title: "retry policy contradicts idempotency"}},
	}}
	own := tm.resetStatus("c1", true)
	if !strings.Contains(own, "# Design resets") || !strings.Contains(own, "F1") || !strings.Contains(own, "design-reset record") {
		t.Fatalf("a Lead that owns cv_reset is told how to record: %s", own)
	}
	narrow := tm.resetStatus("c1", false)
	if !strings.Contains(narrow, "F1") || !strings.Contains(narrow, "blocks every delivery") || strings.Contains(narrow, "design-reset record") || strings.Contains(narrow, "cv_reset") {
		t.Fatalf("a narrowed Lead sees the standing block without the record tool: %s", narrow)
	}
}

// failResetWrite fails exactly the design-reset record write, so the
// record's outcome on the Server stays unknown while the run continues.
type failResetWrite struct {
	*recSink
	resetCalls int
}

func (s *failResetWrite) RecordReview(ctx context.Context, r p.Review) error {
	if r.Decision == p.DecisionReset {
		s.mu.Lock()
		s.resetCalls++
		s.mu.Unlock()
		return fmt.Errorf("decision ref unavailable")
	}
	return s.recSink.RecordReview(ctx, r)
}

// TestResetWriteUnknownOutcomeCannotCarryOrPublish: the reviewer approves, a
// pure progress inquiry leaves the approval standing, and the Lead opens a
// design reset whose record write never confirms. The run must not reuse
// the standing approval, must not publish over the possibly-recorded reset,
// must keep the diagnosis visible and must not retry the write — the next
// claim reads the Server's records back.
func TestResetWriteUnknownOutcomeCannotCarryOrPublish(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "reset-carry-digest-1"
	j.Branch = "clickvibe/reset-carry"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_reset","arguments":{"summary":"the retry rule fails across entries; rework needed","findings":[{"severity":"reset","title":"retry policy contradicts idempotency"}]}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	var inner *recSink
	inner = &recSink{memSink: memSink{repo: repo, onRead: func(n int) {
		if n == 3 { // the approve gate: a pure progress inquiry lands, the approval stands
			inner.comments = append(inner.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "how is it going?"})
		}
	}}}
	sink := &failResetWrite{recSink: inner}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run failed: %v %v", err, sink.kinds())
	}
	if r.Status == "ready" {
		t.Fatalf("a reset with an unknown write outcome must not publish: %+v", r)
	}
	if len(publishes(&inner.memSink)) != 0 {
		t.Fatal("nothing may publish over the possibly-recorded reset", inner.kinds())
	}
	// The standing approval was neither carried nor silently dropped into a
	// fresh review: the carry names the unwritten round instead.
	if inner.hasEvent("note", "Carried the standing approval") {
		t.Fatal("the standing approval must not carry over a reset with an unknown write outcome", inner.kinds())
	}
	if !inner.hasEvent("note", "unwritten round") {
		t.Fatal("the carry refusal must name the unwritten round", inner.kinds())
	}
	// The diagnosis stays visible with its cause, and the write is never
	// retried.
	if !inner.hasEvent("note", "could not be recorded") || !inner.hasEvent("note", "decision ref unavailable") {
		t.Fatal("the unknown reset write must keep its diagnostic to the lead", inner.kinds())
	}
	sink.mu.Lock()
	calls := sink.resetCalls
	sink.mu.Unlock()
	if calls != 1 {
		t.Fatalf("the failed write is never retried: %d attempts", calls)
	}
	if n := modelTurns(&inner.memSink, "review"); n != 1 {
		t.Fatalf("a fresh review must not start over the unknown outcome: %d reviewer sessions", n)
	}
	if rec := rounds(inner); len(rec) != 1 || rec[0].Decision != "approve" {
		t.Fatalf("the failed reset write recorded nothing: %+v", rec)
	}
}
