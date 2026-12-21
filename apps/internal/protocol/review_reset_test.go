package protocol

import (
	"strings"
	"testing"
)

// resetOpen builds the formal conclusion that raises the design reset: a
// reviewer stating one reset-severity finding over the shared candidate.
func resetOpen(round int, head string) Review {
	return Review{Round: round, Decision: "changes", Message: "the retry rule is wrong across every entry point",
		Head: head, Base: "base1", Digest: "d1", Reviewer: "builtin", Guidance: "aa110001",
		Findings: []Finding{{ID: "F1", Severity: SeverityReset, Title: "retry policy contradicts idempotency",
			Detail: "web, API and job runner each retry with their own backoff"}}}
}

// resetLead builds the Lead's design-reset record: the dedicated decision
// that opens the reset or states its progress, bound to the candidate it
// was opened on.
func resetLead(round int, head, message string) Review {
	return Review{Decision: DecisionReset, Round: round, Message: message, Member: "lead",
		Head: head, Base: "base1", Digest: "d1",
		Findings: []Finding{{ID: "F1", Severity: SeverityReset, Title: "retry policy contradicts idempotency"}}}
}

// settled restates finding id with the given status and this round's basis.
func settled(id, status, basis string) Finding {
	return Finding{ID: id, Severity: SeverityReset, Title: "retry policy contradicts idempotency",
		Status: status, Basis: basis}
}

// leadProgress is the Lead's design-reset record restating the given reset
// findings open — new progress on the rework, bound to the candidate.
func leadProgress(round int, head, message string, fs ...Finding) Review {
	if len(fs) == 0 {
		fs = []Finding{{ID: "F1", Severity: SeverityReset, Title: "retry policy contradicts idempotency"}}
	}
	return Review{Decision: DecisionReset, Round: round, Message: message, Member: "lead",
		Head: head, Base: "base1", Digest: "d1", Findings: fs}
}

// reworkInvite opens one batch with a delivery reviewer and a formally
// delegated specialist.
func reworkInvite(round int) Review {
	return Review{Decision: DecisionInvite, Round: round, Message: "rework review",
		Head: "c1", Base: "base1", Digest: "d1", Assignments: []ReviewAssignment{
			{Member: "ra", Reviewer: "defa", Guidance: "gv1"},
			{Member: "sp", Reviewer: "defsp", Guidance: "gv2", Kind: KindSpecialist, Scope: "retry semantics"},
		}}
}

// specialistVerdict answers the rework invitation as the delegated
// specialist, optionally stating the reset's fate within its assigned scope.
func specialistVerdict(round int, decision, message string, fs ...Finding) Review {
	r := Review{Round: round, Decision: decision, Message: message, Kind: KindSpecialist,
		Invite: 2, Member: "sp", Assigned: "retry semantics", Scope: "retry recheck across every entry point",
		Reviewer: "defsp", Guidance: "gv2", Head: "c1", Base: "base1", Digest: "d1"}
	if len(fs) > 0 {
		r.Findings = fs
	}
	return r
}

// soloInvite opens one batch with a single delivery reviewer.
func soloInvite(round int) Review {
	return Review{Decision: DecisionInvite, Round: round, Message: "rework review",
		Head: "c1", Base: "base1", Digest: "d1", Assignments: []ReviewAssignment{
			{Member: "ra", Reviewer: "defa", Guidance: "gv1"},
		}}
}

// deliveryVerdict answers the invitation at round 2 as its delivery
// reviewer.
func deliveryVerdict(round int, decision, message string, fs ...Finding) Review {
	return deliveryVerdictAt(round, 2, decision, message, fs...)
}

// deliveryVerdictAt answers the invitation at the given round as its
// delivery reviewer.
func deliveryVerdictAt(round, invite int, decision, message string, fs ...Finding) Review {
	r := Review{Round: round, Decision: decision, Message: message, Invite: invite, Member: "ra",
		Reviewer: "defa", Guidance: "gv1", Head: "c1", Base: "base1", Digest: "d1"}
	if len(fs) > 0 {
		r.Findings = fs
	}
	return r
}

// approveOn builds a default delivery review bound to the given candidate.
func approveOn(round int, head, digest, message string, fs ...Finding) Review {
	r := Review{Round: round, Decision: "approve", Message: message,
		Head: head, Base: "base1", Digest: digest, Reviewer: "builtin", Guidance: "aa110001"}
	if len(fs) > 0 {
		r.Findings = fs
	}
	return r
}

// TestResetRecordContract: the Lead's design-reset record is an operational
// record of its own — it opens the reset or states its progress, states the
// reset finding itself, and never carries a review judgment or settles the
// reset. Any settlement attempt, foreign finding or review-shaped field
// refuses the record.
func TestResetRecordContract(t *testing.T) {
	ok := resetLead(2, "c1", "opened: three entry points retry with their own backoff")
	if err := ok.Validate(); err != nil {
		t.Fatalf("the Lead's reset record validates: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*Review)
		want string
	}{
		{"no member", func(r *Review) { r.Member = "" }, "names the Lead"},
		{"a forged member id", func(r *Review) { r.Member = "rv1" }, "names the Lead"},
		{"no message", func(r *Review) { r.Message = " " }, "trigger reason"},
		{"no round", func(r *Review) { r.Round = 0 }, "program-assigned round"},
		{"no finding", func(r *Review) { r.Findings = nil }, "reset finding it opens or maintains"},
		{"non-reset finding", func(r *Review) { r.Findings[0].Severity = SeverityGap }, "records the reset finding only"},
		{"lead settles", func(r *Review) { r.Findings[0] = settled("F1", StatusResolved, "rewrote the retry layer") },
			"never settles the reset"},
		{"lead overturns", func(r *Review) { r.Findings[0] = settled("F1", StatusOverturned, "the rule was fine") },
			"never settles the reset"},
		{"reviewer identity", func(r *Review) { r.Reviewer, r.Guidance = "x", "gv" }, "no reviewer's conclusion"},
		{"review kind", func(r *Review) { r.Kind = KindSpecialist }, "no review kind"},
		{"answers an invitation", func(r *Review) { r.Invite = 1 }, "answers no review invitation"},
		{"assignments", func(r *Review) { r.Assignments = []ReviewAssignment{{Member: "m", Reviewer: "d", Guidance: "g"}} },
			"organizes nobody"},
		{"review scope", func(r *Review) { r.Scope = "retry" }, "binds no review scope"},
		{"assigned scope", func(r *Review) { r.Assigned = "retry" }, "binds no review scope"},
		{"object", func(r *Review) { r.Object, r.ObjectDigest = "proto", "aa" }, "not on a reviewed object"},
	}
	for _, tc := range cases {
		r := ok
		tc.mut(&r)
		err := r.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: want refusal naming %q, got %v", tc.name, tc.want, err)
		}
	}
}

// TestResetSettlementContract: once a reset stands, only a formal review
// settles it — the complete candidate's delivery review, or a formally
// delegated specialist recheck stating its assigned scope and this round's
// basis. A consult conclusion, a partial pass of an object and a scope-less
// specialist never lift it, whatever they state, and an approval cannot
// ride over a reset finding it states open.
func TestResetSettlementContract(t *testing.T) {
	base := Review{Round: 3, Decision: "changes", Message: "settled", Head: "c1", Base: "base1", Digest: "d1",
		Reviewer: "builtin", Guidance: "aa110001",
		Findings: []Finding{settled("F1", StatusResolved, "one retry layer, verified across all three entries")}}
	if err := base.Validate(); err != nil {
		t.Fatalf("a formal delivery review settles the reset: %v", err)
	}
	consult := base
	consult.Kind, consult.Invite, consult.Member = KindConsult, 2, "adv"
	if err := consult.Validate(); err == nil || !strings.Contains(err.Error(), "a consult conclusion never settles a design reset") {
		t.Fatalf("a consult conclusion must never settle the reset: %v", consult.Validate())
	}
	// A specialist without the formal delegation — no assigned scope, or an
	// assigned scope without the recheck it actually covered — cannot lift
	// the reset either.
	delegated := func(r Review) Review {
		r.Kind, r.Invite, r.Member = KindSpecialist, 2, "sec"
		r.Assigned, r.Scope = "retry semantics", "retry recheck across all entry points"
		return r
	}
	for _, tc := range []struct {
		name string
		mut  func(*Review)
		want string
	}{
		{"no assigned scope", func(r *Review) { r.Assigned = "" }, "only under its formal delegation"},
		{"no stated recheck scope", func(r *Review) { r.Scope = " " }, "stating the scope this recheck actually covered"},
	} {
		r := delegated(base)
		tc.mut(&r)
		if err := r.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: the specialist must not settle the reset: %v", tc.name, r.Validate())
		}
	}
	// The formally delegated recheck settles the reset independently: the
	// assigned scope from the invitation, the scope this round covered, and
	// this round's basis.
	if err := delegated(base).Validate(); err != nil {
		t.Fatalf("a delegated specialist recheck settles the reset: %v", delegated(base).Validate())
	}
	// And the specialist approves its own scope without adjudicating the
	// systemic finding: stating the reset open does not refuse its approval.
	holding := delegated(base)
	holding.Decision = "approve"
	holding.Findings = []Finding{{ID: "F1", Severity: SeverityReset, Title: "retry policy contradicts idempotency"}}
	if err := holding.Validate(); err != nil {
		t.Fatalf("a specialist approval may hold the reset open — it approves its own scope: %v", holding.Validate())
	}
	obj := base
	obj.Object, obj.ObjectDigest = "prototype", strings.Repeat("a", 64)
	if err := obj.Validate(); err == nil || !strings.Contains(err.Error(), "partial pass of an object never settles") {
		t.Fatalf("an object review must never settle the reset: %v", obj.Validate())
	}
	approval := approveOn(3, "c1", "d1", "approved while stating the reset open",
		Finding{ID: "F1", Severity: SeverityReset, Title: "retry policy contradicts idempotency"})
	if err := approval.Validate(); err == nil || !strings.Contains(err.Error(), "unresolved reset finding") {
		t.Fatalf("an approval cannot stand on a reset finding it states open: %v", approval.Validate())
	}
	if err := resetOpen(1, "c1").Validate(); err != nil {
		t.Fatalf("a formal review raises the reset: %v", err)
	}
}

// TestResetBlocksDeliveryAcrossCandidates: the reset blocks every delivery
// while it stands; a formal full-candidate review settles it on the exact
// candidate it judged, that settlement never transfers to a new candidate,
// and the Lead's reset record re-opens the reset without judging anything.
func TestResetBlocksDeliveryAcrossCandidates(t *testing.T) {
	rounds := []Review{resetOpen(1, "c1")}
	if open := UnresolvedFindings(rounds, nil); len(open) != 1 || open[0].ID != "F1" {
		t.Fatalf("the open reset gates like a blocker: %+v", open)
	}
	if _, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), "unresolved findings F1") {
		t.Fatalf("delivery waits on the open reset: %v", reasons)
	}
	// A settlement on the same candidate, recorded by an independent
	// review, lets that approval publish — settling is not approving: until
	// the approval stands, the reset record alone never delivers.
	rounds = append(rounds, approveOn(2, "c1", "d1", "settled",
		settled("F1", StatusResolved, "one retry layer, verified across all three entries")))
	if rec, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) != 0 || rec.Round != 2 {
		t.Fatalf("the settlement on this candidate unblocks the delivery: %d %v", rec.Round, reasons)
	}
	// The same settlement never carries to a new candidate or issue
	// version: reworked work needs a fresh formal settlement of its own.
	if _, reasons := DeliveryReadiness(rounds, "c2", "base1", "d1"); len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), "design reset") {
		t.Fatalf("a settlement bound to c1 never applies to c2: %v", reasons)
	}
	if _, reasons := DeliveryReadiness(rounds, "c1", "base1", "d2"); len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), "design reset") {
		t.Fatalf("a settlement bound to issue version d1 never applies to d2: %v", reasons)
	}
	// The Lead's reset record re-opens the reset without judging: the
	// delivery blocks again on the unresolved finding, and the record alone
	// never publishes or supersedes the approval that stands.
	rounds = append(rounds, resetLead(3, "c2", "progress: the web path still retries its own way"))
	if open := UnresolvedFindings(rounds, nil); len(open) != 1 || open[0].ID != "F1" || open[0].Severity != SeverityReset {
		t.Fatalf("the Lead's reset record re-opens the finding: %+v", open)
	}
	if _, reasons := DeliveryReadiness(rounds, "c2", "base1", "d1"); len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), "unresolved findings F1") {
		t.Fatalf("the re-opened reset blocks again: %v", reasons)
	}
	if _, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) == 0 {
		t.Fatalf("the reset record does not restore an approval it does not bind: %v", reasons)
	}
}

// TestResetSettlementIsBoundAndFormalOnly: the replay trusts only formal
// full-candidate settlements — a consult or object settlement that ever
// entered the history settles nothing, a same-unit hold stands over a
// co-member's settlement, and only an independent re-review of the same
// candidate settles the unit's disagreement.
func TestResetSettlementIsBoundAndFormalOnly(t *testing.T) {
	// A consult settlement smuggled into the history settles nothing:
	// consult never gates, so the reset keeps blocking as an unresolved
	// finding. The same holds for a gated record that could never settle
	// a reset — a partial pass of an object — where the gate names the
	// reset itself instead of trusting the settlement.
	rounds := []Review{resetOpen(1, "c1")}
	consult := approveOn(2, "c1", "d1", "advisory settle")
	consult.Kind = KindConsult
	consult.Findings = []Finding{settled("F1", StatusResolved, "advisory only")}
	rounds = append(rounds, consult)
	if _, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), "unresolved findings F1") {
		t.Fatalf("a consult settlement never lifts the reset: %v", reasons)
	}
	obj := approveOn(2, "c1", "d1", "partial settle")
	obj.Object, obj.ObjectDigest = "prototype", strings.Repeat("a", 64)
	obj.Findings = []Finding{settled("F1", StatusResolved, "checked the prototype only")}
	if _, reasons := DeliveryReadiness([]Review{resetOpen(1, "c1"), obj}, "c1", "base1", "d1"); len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), "design reset") {
		t.Fatalf("an object settlement never lifts the reset: %v", reasons)
	}

	// Two invited delivery reviewers judge the same snapshot: one settles,
	// the other holds the reset open — the hold stands, however the rest of
	// the unit votes, until an independent re-review settles it again.
	inv := Review{Decision: DecisionInvite, Round: 2, Message: "rework review",
		Head: "c1", Base: "base1", Digest: "d1", Assignments: []ReviewAssignment{
			{Member: "ra", Reviewer: "defa", Guidance: "gv1"},
			{Member: "rb", Reviewer: "defb", Guidance: "gv2"},
		}}
	member := func(round int, m, def, decision, message string, fs ...Finding) Review {
		r := Review{Round: round, Decision: decision, Message: message, Invite: 2,
			Member: m, Reviewer: def, Guidance: "gv", Head: "c1", Base: "base1", Digest: "d1"}
		r.Guidance = "gv1"
		if m == "rb" {
			r.Guidance = "gv2"
		}
		if len(fs) > 0 {
			r.Findings = fs
		}
		return r
	}
	rounds = []Review{resetOpen(1, "c1"), inv,
		member(3, "ra", "defa", "approve", "settled", settled("F1", StatusResolved, "one retry layer")),
		member(4, "rb", "defb", "changes", "the job runner still retries its own way",
			Finding{ID: "F1", Severity: SeverityReset, Title: "retry policy contradicts idempotency"})}
	if open := UnresolvedGating(rounds, nil); len(open) != 1 || open[0].ID != "F1" {
		t.Fatalf("the same-unit hold stands over the settlement: %+v", open)
	}
	if _, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), "unresolved findings F1") {
		t.Fatalf("delivery stays blocked while one reviewer holds the reset: %v", reasons)
	}
	// The independent re-review — outside the unit, same candidate —
	// settles it with this round's basis, and only then can it publish.
	rounds = append(rounds, approveOn(5, "c1", "d1", "independently confirmed",
		settled("F1", StatusResolved, "re-ran all three entries on the unified layer")))
	if rec, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) != 0 || rec.Round != 5 {
		t.Fatalf("the independent re-review settles the unit's disagreement: %d %v", rec.Round, reasons)
	}
}

// TestResetDistinguishedFromLocalAndEvidence: the three severities stay
// distinct facts — a local blocker and an evidence gap never turn into a
// design reset, a gap alone blocks without demanding architecture rework,
// and suggestions never gate anything.
func TestResetDistinguishedFromLocalAndEvidence(t *testing.T) {
	rounds := []Review{
		{Round: 1, Decision: "changes", Message: "one bug, one gap", Head: "c1", Base: "base1", Digest: "d1",
			Reviewer: "builtin", Guidance: "aa110001", Findings: []Finding{
				{ID: "F1", Severity: SeverityBlocker, Title: "off-by-one in the export filter"},
				{ID: "F2", Severity: SeverityGap, Title: "no perf evidence"},
			}},
	}
	_, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1")
	joined := strings.Join(reasons, "; ")
	if !strings.Contains(joined, "unresolved findings F1") || !strings.Contains(joined, "F2") || strings.Contains(joined, "design reset") {
		t.Fatalf("a local blocker and a gap block without any design reset: %v", reasons)
	}
	rounds = append(rounds, approveOn(2, "c1", "d1", "both handled", []Finding{
		{ID: "F1", Severity: SeverityBlocker, Title: "off-by-one", Status: StatusResolved, Basis: "fixed and re-run"},
		{ID: "F2", Severity: SeverityGap, Title: "no perf evidence", Status: StatusResolved, Basis: "benchmark attached"},
	}...))
	if rec, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) != 0 || rec.Round != 2 {
		t.Fatalf("settling the local defect and the gap needs no rework: %d %v", rec.Round, reasons)
	}
	// A suggestion never gates, and the tracker keeps the reset severity a
	// restatement cannot downgrade.
	rounds = []Review{resetOpen(1, "c1"),
		{Round: 2, Decision: "changes", Message: "note", Head: "c1", Base: "base1", Digest: "d1",
			Reviewer: "builtin", Guidance: "aa110001", Findings: []Finding{
				{ID: "F2", Severity: SeveritySuggestion, Title: "rename the helper"},
			}}}
	if _, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); !strings.Contains(strings.Join(reasons, "; "), "unresolved findings F1") || strings.Contains(strings.Join(reasons, "; "), "F2") {
		t.Fatalf("the suggestion never gates; the reset does: %v", reasons)
	}
	if f := ReplayFindings(rounds)["F1"]; f.Severity != SeverityReset {
		t.Fatalf("the reset severity is bound to the finding's identity: %+v", f)
	}
}

// TestResetSpecialistRecheckInBatch: the formally delegated specialist
// settles the reset inside the delivery reviewer's batch — the shared kind
// rule never demands the specialist adjudicate another reviewer's systemic
// finding, its settlement stands on the candidate it judged, and the
// delivery still needs its own reviewer's approval of the complete
// candidate before it can publish.
func TestResetSpecialistRecheckInBatch(t *testing.T) {
	// The shared kind rule on one open reset: the specialist approval is
	// not held to it, the delivery approval is, and a consult or a partial
	// object pass is gated by nothing.
	open := []Review{resetOpen(1, "c1")}
	if got := UnresolvedForReview(KindSpecialist, "", open, nil); len(got) != 0 {
		t.Fatalf("a specialist approval is never required to adjudicate the reset: %+v", got)
	}
	if got := UnresolvedForReview("", "", open, nil); len(got) != 1 || got[0].ID != "F1" {
		t.Fatalf("the delivery approval must answer the open reset: %+v", got)
	}
	if got := UnresolvedForReview(KindConsult, "", open, nil); got != nil {
		t.Fatalf("a consult gates on nothing: %+v", got)
	}
	if got := UnresolvedForReview("", "design.md", open, nil); got != nil {
		t.Fatalf("a partial object pass gates on nothing: %+v", got)
	}

	// The delegated specialist settles the reset inside the batch. Settling
	// is not approving: the delivery stays blocked on the missing delivery
	// vote, not on the reset, and the settlement stands on this candidate.
	rounds := append(open, reworkInvite(2), specialistVerdict(3, "approve", "rechecked the retry layer",
		settled("F1", StatusResolved, "one retry layer, re-run across all three entries")))
	if openItems := UnresolvedGating(rounds, nil); len(openItems) != 0 {
		t.Fatalf("the specialist's settlement closed the reset: %+v", openItems)
	}
	if stale := UnsettledResets(rounds, "c1", "base1", "d1"); len(stale) != 0 {
		t.Fatalf("the settlement applies on the candidate it judged: %+v", stale)
	}
	_, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1")
	joined := strings.Join(reasons, "; ")
	if len(reasons) == 0 || !strings.Contains(joined, `"ra"`) || strings.Contains(joined, "design reset") || strings.Contains(joined, "unresolved findings") {
		t.Fatalf("settling is not approving — the delivery vote is what blocks: %v", reasons)
	}
	// The settlement binds exactly the candidate and version it judged.
	if stale := UnsettledResets(rounds, "c2", "base1", "d1"); len(stale) != 1 || stale[0].ID != "F1" {
		t.Fatalf("a reworked candidate needs a fresh settlement: %+v", stale)
	}

	// The delivery reviewer concludes: the approval of the complete
	// candidate is what publishes, and it can stand because the reset is
	// already settled with basis.
	rounds = append(rounds, deliveryVerdict(4, "approve", "the reworked candidate holds",
		settled("F1", StatusResolved, "confirmed on the unified layer")))
	if rec, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) != 0 || rec.Round != 4 {
		t.Fatalf("the delivery approval publishes over the settled reset: %d %v", rec.Round, reasons)
	}
}

// TestResetSettlementLateProgress: a Lead progress record on the same reset
// that lands at or after the invitation postdates the batch's snapshot, so
// the batch's older evidence cannot lift the updated reset — while progress
// recorded before the invitation is judged on top, progress on another
// reset leaves the settlement untouched, and an independent re-review that
// saw the progress settles again as before.
func TestResetSettlementLateProgress(t *testing.T) {
	settle := deliveryVerdict(4, "approve", "settled from the snapshot we judged",
		settled("F1", StatusResolved, "one retry layer, re-run across all three entries"))

	// Progress after the invitation: the batch's settlement cannot stand.
	rounds := []Review{resetOpen(1, "c1"), soloInvite(2),
		leadProgress(3, "c1", "progress: the job runner still retries its own way"),
		settle}
	if got := UnresolvedGating(rounds, nil); len(got) != 0 {
		t.Fatalf("the settlement reads closed in the tracker: %+v", got)
	}
	if stale := UnsettledResets(rounds, "c1", "base1", "d1"); len(stale) != 1 || stale[0].ID != "F1" {
		t.Fatalf("the progress the batch never saw keeps the reset unsettled: %+v", stale)
	}
	if _, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), "design reset") {
		t.Fatalf("delivery waits for a settlement of the updated reset: %v", reasons)
	}
	// An independent re-review judged the progress record itself: its
	// settlement stands and the delivery can follow.
	rounds = append(rounds, approveOn(5, "c1", "d1", "independently confirmed",
		settled("F1", StatusResolved, "re-ran every entry on the unified layer")))
	if stale := UnsettledResets(rounds, "c1", "base1", "d1"); len(stale) != 0 {
		t.Fatalf("the re-review settles the updated reset: %+v", stale)
	}
	if rec, reasons := DeliveryReadiness(rounds, "c1", "base1", "d1"); len(reasons) != 0 || rec.Round != 5 {
		t.Fatalf("the independent settlement publishes: %d %v", rec.Round, reasons)
	}

	// Progress before the invitation is inside the batch's snapshot: the
	// same conclusion settles the updated reset, and is not mis-refused.
	before := []Review{resetOpen(1, "c1"),
		leadProgress(2, "c1", "progress: the rework is underway"),
		soloInvite(3), deliveryVerdictAt(4, 3, "approve", "settled with the progress in view",
			settled("F1", StatusResolved, "verified the layer against the latest progress"))}
	if stale := UnsettledResets(before, "c1", "base1", "d1"); len(stale) != 0 {
		t.Fatalf("a conclusion that judged the progress settles the updated reset: %+v", stale)
	}
	if rec, reasons := DeliveryReadiness(before, "c1", "base1", "d1"); len(reasons) != 0 || rec.Round != 4 {
		t.Fatalf("the applicable same-batch conclusion delivers: %d %v", rec.Round, reasons)
	}

	// Progress on another reset is unrelated: the batch's settlement of F1
	// keeps standing, and F2's own open state is what blocks.
	two := Review{Round: 1, Decision: "changes", Message: "two resets", Head: "c1", Base: "base1", Digest: "d1",
		Reviewer: "builtin", Guidance: "aa110001", Findings: []Finding{
			{ID: "F1", Severity: SeverityReset, Title: "retry policy contradicts idempotency"},
			{ID: "F2", Severity: SeverityReset, Title: "auth cache drifts per entry point"}}}
	unrelated := []Review{two, soloInvite(2),
		leadProgress(3, "c1", "progress: the auth rework is underway",
			Finding{ID: "F2", Severity: SeverityReset, Title: "auth cache drifts per entry point"}),
		deliveryVerdict(4, "approve", "settled the retry reset", settled("F1", StatusResolved, "one retry layer"))}
	if stale := UnsettledResets(unrelated, "c1", "base1", "d1"); len(stale) != 0 {
		t.Fatalf("progress on another reset never invalidates this settlement: %+v", stale)
	}
	_, reasons := DeliveryReadiness(unrelated, "c1", "base1", "d1")
	joined := strings.Join(reasons, "; ")
	if !strings.Contains(joined, "F2") || !strings.Contains(joined, "unresolved findings") || strings.Contains(joined, "design reset F1") {
		t.Fatalf("the unrelated reset's open state is what blocks: %v", reasons)
	}
}

// TestConclusionNeverNamesTheLeadMember: the built-in lead identity records
// design resets only. A reviewer conclusion naming it is refused outright —
// no crafted record can self-settle a reset, or stand as an approval, under
// the one identity no reviewer assignment can ever hold — while the Lead's
// own reset record keeps its identity and the same reviewers' conclusions
// validate unchanged under their real member ids.
func TestConclusionNeverNamesTheLeadMember(t *testing.T) {
	r := approveOn(2, "c1", "d1", "settled and approved", settled("F1", StatusResolved, "re-ran every entry point"))
	if err := r.Validate(); err != nil {
		t.Fatalf("the default reviewer's settling approval validates: %v", err)
	}
	r.Member = "lead"
	if err := r.Validate(); err == nil || !strings.Contains(err.Error(), "lead") {
		t.Fatalf("a conclusion naming the built-in lead is refused: %v", err)
	}
	inv := deliveryVerdict(3, "approve", "the unit's approval")
	inv.Member = "lead"
	if err := inv.Validate(); err == nil || !strings.Contains(err.Error(), "lead") {
		t.Fatalf("an invited conclusion naming the lead is refused: %v", err)
	}
	inv.Member = "ra"
	if err := inv.Validate(); err != nil {
		t.Fatalf("the invited conclusion under its own member id validates: %v", err)
	}
	if err := resetLead(4, "c1", "progress: the rework is underway").Validate(); err != nil {
		t.Fatalf("the Lead's reset record keeps the lead identity: %v", err)
	}
}
