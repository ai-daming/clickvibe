package protocol

import (
	"strings"
	"testing"
)

// seededHistory is the shape the Server hands a new claim: two recorded
// rounds, one open blocker, one open evidence gap.
func seededHistory() []Review {
	return []Review{
		{Round: 1, Decision: "changes", Message: "export must stream", Head: "cafe000", Base: "base000",
			Reviewer: "builtin", Guidance: "aa110001",
			Findings: []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "export drops rows", Detail: "trigger: 10k rows"}}},
		{Round: 2, Decision: "wait", Message: "need the perf numbers", Head: "cafe000", Base: "base000",
			Reviewer: "qa-eye", Guidance: "bb220002",
			Findings: []Finding{{ID: "F2", Severity: SeverityGap, Title: "no perf evidence"}}},
	}
}

// inviteAt builds one atomic invitation event: the Lead's single record
// opening a batch, binding its whole roster before any session starts.
func inviteAt(round int, brief string, as ...ReviewAssignment) Review {
	return Review{Decision: DecisionInvite, Message: brief, Round: round,
		Head: "c", Base: "b", Digest: "d", Assignments: as}
}

// roster returns a fresh assignment list, so one test case mutating its
// roster never rewrites another case's through a shared backing array.
func roster(as ...ReviewAssignment) []ReviewAssignment {
	return append([]ReviewAssignment(nil), as...)
}

// invitedConcl builds one conclusion answering the invitation recorded at
// the given round.
func invitedConcl(round, inv int, member, decision, message string) Review {
	return Review{Round: round, Decision: decision, Message: message, Head: "c", Base: "b", Digest: "d",
		Reviewer: "x", Guidance: "gv", Member: member, Invite: inv}
}

// TestReplayFindingsLatestJudgmentWins: a later round's judgment is what
// the tracker holds; a finding nobody mentioned again stays open, and the
// severity a finding was first recorded with is never downgraded by a later
// restatement — retiring a wrong judgment needs an explicit overturn.
func TestReplayFindingsLatestJudgmentWins(t *testing.T) {
	rounds := append(seededHistory(), Review{
		Round: 3, Decision: "changes", Message: "re-check", Reviewer: "qa-eye", Guidance: "bb220003",
		Findings: []Finding{
			{ID: "F1", Severity: SeveritySuggestion, Title: "export drops rows", Status: StatusResolved, Basis: "streamed the fixture"},
			// F2 is not mentioned: it stays open.
		},
	})
	state := ReplayFindings(rounds)
	if f := state["F1"]; f.Status != StatusResolved || f.Basis != "streamed the fixture" {
		t.Fatalf("the latest judgment wins: %+v", f)
	}
	if f := state["F2"]; f.Status != StatusOpen {
		t.Fatalf("an unmentioned finding stays open: %+v", f)
	}
	// A restatement without a status changes nothing about the judgment.
	rounds = append(seededHistory(), Review{
		Round: 3, Decision: "changes", Message: "still there", Reviewer: "qa-eye", Guidance: "bb220003",
		Findings: []Finding{{ID: "F1", Severity: SeveritySuggestion, Title: "renamed"}}},
	)
	if f := ReplayFindings(rounds)["F1"]; f.Status != StatusOpen || f.Title != "renamed" || f.Severity != SeverityBlocker {
		t.Fatalf("a bare restatement keeps the finding open with its own severity: %+v", f)
	}
	// An invitation event organizes a batch and states no judgment: it
	// neither adds findings nor disturbs the tracker.
	org := inviteAt(4, "organize", ReviewAssignment{Member: "a", Reviewer: "x", Guidance: "gv"})
	if state := ReplayFindings(append(seededHistory(), org)); len(state) != 2 {
		t.Fatalf("an invitation event is inert in the tracker: %v", state)
	}
}

// TestUnresolvedFindingsGate: the shared approval gate. Only resolved or
// overturned — with this round's basis — closes an open blocker or gap;
// restating it as open or as a suggestion never does; new findings count;
// suggestions never block.
func TestUnresolvedFindingsGate(t *testing.T) {
	history := seededHistory()
	cases := []struct {
		name    string
		stated  []Finding
		wantIDs []string
	}{
		{"silence", nil, []string{"F1", "F2"}},
		{"restated open", []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "export drops rows", Status: StatusOpen}}, []string{"F1", "F2"}},
		{"downgraded to suggestion, still open", []Finding{{ID: "F1", Severity: SeveritySuggestion, Title: "export drops rows", Status: StatusOpen}}, []string{"F1", "F2"}},
		{"resolved without basis is refused earlier; here unresolved", []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "x"}}, []string{"F1", "F2"}},
		{"one of two answered", []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "export drops rows", Status: StatusResolved, Basis: "streamed"}}, []string{"F2"}},
		{"gap overturned with basis", []Finding{
			{ID: "F1", Severity: SeverityBlocker, Title: "export drops rows", Status: StatusResolved, Basis: "streamed"},
			{ID: "F2", Severity: SeverityGap, Title: "no perf evidence", Status: StatusOverturned, Basis: "the perf run was never required"},
		}, nil},
		{"new blocker blocks", []Finding{{Severity: SeverityBlocker, Title: "fresh defect"}}, []string{"", "F1", "F2"}},
		{"new suggestion never blocks", []Finding{{Severity: SeveritySuggestion, Title: "rename the flag"}}, []string{"F1", "F2"}},
	}
	for _, tc := range cases {
		open := UnresolvedFindings(history, tc.stated)
		if got := idsOf(open); strings.Join(got, ",") != strings.Join(tc.wantIDs, ",") {
			t.Fatalf("%s: unresolved = %v, want %v", tc.name, got, tc.wantIDs)
		}
	}
	// The same gate over a clean history: nothing blocks.
	if open := UnresolvedFindings(nil, nil); len(open) != 0 {
		t.Fatalf("a clean history has no unresolved findings: %v", open)
	}
}

func idsOf(fs []Finding) []string {
	ids := make([]string, len(fs))
	for i, f := range fs {
		ids[i] = f.ID
	}
	return ids
}

// TestValidateFindingRefs: a reference must name a finding the history
// tracks; a new finding omits the ID.
func TestValidateFindingRefs(t *testing.T) {
	history := seededHistory()
	if err := ValidateFindingRefs(history, []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "x", Status: StatusResolved, Basis: "b"}}); err != nil {
		t.Fatalf("a tracked reference is valid: %v", err)
	}
	if err := ValidateFindingRefs(history, []Finding{{ID: "F9", Severity: SeverityGap, Title: "x"}}); err == nil || !strings.Contains(err.Error(), "unknown finding") {
		t.Fatalf("an unknown reference is refused: %v", err)
	}
	if err := ValidateFindingRefs(history, []Finding{{Severity: SeverityGap, Title: "new"}}); err != nil {
		t.Fatalf("a new finding carries no ID: %v", err)
	}
}

// TestNextFindingIDContinuesAcrossClaims: numbering continues from the
// highest recorded F-number, and sorting puts F10 after F9.
func TestNextFindingIDContinuesAcrossClaims(t *testing.T) {
	if got := NextFindingID(nil); got != "F1" {
		t.Fatalf("an empty history starts at F1: %s", got)
	}
	rounds := []Review{{Round: 1, Decision: "changes", Message: "x", Findings: []Finding{
		{ID: "F9", Severity: SeverityBlocker, Title: "a"},
		{ID: "F10", Severity: SeverityGap, Title: "b"},
	}}}
	if got := NextFindingID(rounds); got != "F11" {
		t.Fatalf("numbering continues past F10: %s", got)
	}
	ids := []string{"F10", "F2", "F9", "F1"}
	SortFindingIDs(ids)
	if strings.Join(ids, ",") != "F1,F2,F9,F10" {
		t.Fatalf("F10 follows F9: %v", ids)
	}
}

// TestReviewValidateContractEdges: a reviewed object binds its content
// digest, an approval naming an object is a valid partial pass (delivery
// refuses it outright), and each tracked finding is stated once per record.
func TestReviewValidateContractEdges(t *testing.T) {
	base := Review{Round: 1, Decision: "changes", Message: "x", Head: "h", Base: "b", Digest: "d", Reviewer: "r", Guidance: "g"}
	if err := (Review{}).Validate(); err == nil {
		t.Fatal("an empty record is invalid")
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("a minimal record is valid: %v", err)
	}
	obj := base
	obj.Object, obj.ObjectDigest = "report.md", ""
	if err := obj.Validate(); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("an object without its content digest is refused: %v", err)
	}
	approve := base
	approve.Decision, approve.Object, approve.ObjectDigest = "approve", "report.md", "aa"
	if err := approve.Validate(); err != nil {
		t.Fatalf("an approval naming an object is a partial pass of that object: %v", err)
	}
	approveUnresolved := approve
	approveUnresolved.Findings = []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "still broken"}}
	if err := approveUnresolved.Validate(); err != nil {
		t.Fatalf("a partial pass is not gated by the candidate's open findings: %v", err)
	}
	dup := base
	dup.Findings = []Finding{
		{ID: "F1", Severity: SeverityBlocker, Title: "a"},
		{ID: "F1", Severity: SeverityBlocker, Title: "a", Status: StatusResolved, Basis: "b"},
	}
	if err := dup.Validate(); err == nil || !strings.Contains(err.Error(), "once") {
		t.Fatalf("a finding stated twice in one record is refused: %v", err)
	}
}

// TestGatingSkipsConsultRounds: consult conclusions inform the Lead but
// never gate. A consult blocker never blocks an approval or a delivery, a
// consult judgment cannot close a formal finding, and a formal restatement
// of a consult-origin finding stays advisory.
func TestGatingSkipsConsultRounds(t *testing.T) {
	history := []Review{
		{Round: 1, Decision: "changes", Message: "formal blocker", Reviewer: "builtin", Guidance: "g",
			Findings: []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "races on close"}}},
		{Round: 2, Decision: "changes", Message: "advisory only", Kind: KindConsult, Invite: 3, Reviewer: "peer", Guidance: "g",
			Findings: []Finding{{ID: "F2", Severity: SeverityBlocker, Title: "naming could be clearer"}}},
	}
	if open := UnresolvedGating(history, nil); len(open) != 1 || open[0].ID != "F1" {
		t.Fatalf("a consult blocker must never gate: %+v", open)
	}
	// A consult round cannot close a formal finding for gating purposes.
	closed := append(append([]Review(nil), history...), Review{Round: 3, Decision: "approve", Message: "m", Kind: KindConsult, Invite: 3, Reviewer: "peer", Guidance: "g",
		Findings: []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "races on close", Status: StatusResolved, Basis: "retried"}}})
	if open := UnresolvedGating(closed, nil); len(open) != 1 || open[0].ID != "F1" {
		t.Fatalf("only a formal judgment closes a formal finding: %+v", open)
	}
	// A formal round restating a consult-origin finding asserts it formally:
	// from that recorded round on it gates like any formal finding.
	restated := append(append([]Review(nil), history...), Review{Round: 3, Decision: "changes", Message: "m", Reviewer: "builtin", Guidance: "g",
		Findings: []Finding{{ID: "F2", Severity: SeverityBlocker, Title: "naming could be clearer", Status: StatusOpen}}})
	if open := UnresolvedGating(restated, nil); len(open) != 2 {
		t.Fatalf("a formal restatement makes the consult-origin finding gate: %+v", open)
	}
	// A formal round CAN close the formal finding, and then nothing gates.
	resolved := append(append([]Review(nil), history...), Review{Round: 3, Decision: "approve", Message: "m", Reviewer: "builtin", Guidance: "g",
		Findings: []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "races on close", Status: StatusResolved, Basis: "lock added"}}})
	if open := UnresolvedGating(resolved, nil); len(open) != 0 {
		t.Fatalf("a formal resolution closes the formal finding: %+v", open)
	}
	// Invitation events organize a batch and state no judgment: recording
	// one never adds a gate and never removes one.
	org := inviteAt(4, "organize",
		ReviewAssignment{Member: "sec", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: "scope"},
		ReviewAssignment{Member: "peer", Reviewer: "peerdef", Guidance: "gv", Kind: KindConsult})
	if open := UnresolvedGating(append(append([]Review(nil), history...), org), nil); len(open) != 1 || open[0].ID != "F1" {
		t.Fatalf("an invitation event is inert in the gate: %+v", open)
	}
	// Validation accepts the consult kind and refuses an unknown one.
	valid := Review{Round: 4, Decision: "wait", Message: "m", Kind: KindConsult, Invite: 3, Reviewer: "peer", Guidance: "g", Member: "peer"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("the consult kind is valid: %v", err)
	}
	bogus := valid
	bogus.Kind = "vote"
	if err := bogus.Validate(); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("an unknown kind is refused: %v", err)
	}
}

// TestDeliveryReadinessKinds: the shared delivery rule — the latest
// delivery-kind conclusion must approve the complete candidate and no
// formal finding may stay open. A specialist approval after the delivery
// approval does not stand in the way; a specialist blocker does; a consult
// blocker never does; a partial object pass as the latest delivery
// conclusion blocks; an overturned blocker reopens the delivery.
func TestDeliveryReadinessKinds(t *testing.T) {
	approve1 := Review{Round: 1, Decision: "approve", Message: "ok", Head: "c1", Base: "b", Digest: "d", Reviewer: "builtin", Guidance: "g"}
	specOK := Review{Round: 2, Decision: "approve", Message: "scope holds", Kind: KindSpecialist, Invite: 5, Reviewer: "sec", Guidance: "g", Member: "sec"}
	rec, reasons := DeliveryReadiness([]Review{approve1, specOK}, "c1", "b", "d")
	if len(reasons) != 0 || rec.Round != 1 {
		t.Fatalf("a specialist approval after the delivery approval does not block: %+v %v", rec, reasons)
	}
	consultBlock := Review{Round: 2, Decision: "changes", Message: "advisory", Kind: KindConsult, Invite: 6, Reviewer: "peer", Guidance: "g", Member: "peer",
		Findings: []Finding{{ID: "F2", Severity: SeverityBlocker, Title: "naming"}}}
	if _, reasons := DeliveryReadiness([]Review{approve1, consultBlock}, "c1", "b", "d"); len(reasons) != 0 {
		t.Fatalf("a consult blocker never blocks the delivery: %v", reasons)
	}
	specBlock := Review{Round: 2, Decision: "changes", Message: "scope fails", Kind: KindSpecialist, Invite: 5, Reviewer: "sec", Guidance: "g", Member: "sec",
		Findings: []Finding{{ID: "F3", Severity: SeverityBlocker, Title: "injection"}}}
	_, reasons = DeliveryReadiness([]Review{approve1, specBlock}, "c1", "b", "d")
	if len(reasons) != 1 || !strings.Contains(reasons[0], "F3") {
		t.Fatalf("a specialist blocker blocks the delivery: %v", reasons)
	}
	// Independent re-review overturns the specialist blocker with basis:
	// the overturning round is an independent unit — a fresh invitation —
	// so the delivery is unblocked, and the publishable record is still the
	// delivery approval.
	overturn := Review{Round: 3, Decision: "wait", Message: "re-checked", Kind: KindSpecialist, Invite: 7, Reviewer: "sec2", Guidance: "g", Member: "sec2",
		Findings: []Finding{{ID: "F3", Severity: SeverityBlocker, Title: "injection", Status: StatusOverturned, Basis: "parameterized query verified"}}}
	rec, reasons = DeliveryReadiness([]Review{approve1, specBlock, overturn}, "c1", "b", "d")
	if len(reasons) != 0 || rec.Round != 1 {
		t.Fatalf("an overturn with basis reopens the delivery: %+v %v", rec, reasons)
	}
	partial := Review{Round: 2, Decision: "approve", Message: "object only", Object: "design.md", ObjectDigest: "aa", Reviewer: "builtin", Guidance: "g"}
	_, reasons = DeliveryReadiness([]Review{approve1, partial}, "c1", "b", "d")
	blocked := false
	for _, r := range reasons {
		if strings.Contains(r, "design.md") {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("a partial object pass as the latest delivery conclusion blocks: %v", reasons)
	}
	veto := Review{Round: 2, Decision: "changes", Message: "no", Reviewer: "builtin", Guidance: "g"}
	_, reasons = DeliveryReadiness([]Review{approve1, veto}, "c1", "b", "d")
	superseded := false
	for _, r := range reasons {
		if strings.Contains(r, "superseded") {
			superseded = true
		}
	}
	if !superseded {
		t.Fatalf("a later delivery veto supersedes the approval: %v", reasons)
	}
	if _, reasons := DeliveryReadiness(nil, "c1", "b", "d"); len(reasons) == 0 {
		t.Fatal("an empty history cannot deliver")
	}
	consultOnly := []Review{{Round: 1, Decision: "approve", Message: "advisory ok", Kind: KindConsult, Invite: 3, Reviewer: "peer", Guidance: "g", Member: "peer"}}
	if _, reasons := DeliveryReadiness(consultOnly, "c1", "b", "d"); len(reasons) == 0 {
		t.Fatal("a consult approval alone can never publish the candidate")
	}
}

// TestDeliveryReadinessScopes: the Lead's invited formal scopes gate the
// delivery as recorded invitation assignments, independent of the roster.
// Every specialist commissioned for a scope in the latest invitation for it
// must approve the bound content: a wait or a veto from any of them, or a
// missing vote, leaves the scope unmet; an approval bound to another
// candidate, baseline or issue version does not satisfy it; an object
// specialist never substitutes for a Git scope; a consult invite never
// opens a requirement; re-inviting a scope demands a fresh approval even
// from a replacement reviewer; and an object scope binds its invited
// content digest at this issue version.
func TestDeliveryReadinessScopes(t *testing.T) {
	approve := Review{Round: 1, Decision: "approve", Message: "ok", Head: "c2", Base: "b2", Digest: "d2", Reviewer: "builtin", Guidance: "g"}
	inviteSec := inviteAt(2, "organize", ReviewAssignment{Member: "sec", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: "security"})
	secApprove := Review{Round: 3, Decision: "approve", Message: "scope holds", Kind: KindSpecialist, Invite: 2, Assigned: "security",
		Head: "c2", Base: "b2", Digest: "d2", Reviewer: "secdef", Guidance: "gv", Member: "sec"}
	rec, reasons := DeliveryReadiness([]Review{approve, inviteSec, secApprove}, "c2", "b2", "d2")
	if len(reasons) != 0 || rec.Round != 1 {
		t.Fatalf("a satisfying specialist approval completes the scope: %+v %v", rec, reasons)
	}
	// Without the specialist approval the scope blocks the delivery.
	_, reasons = DeliveryReadiness([]Review{approve, inviteSec}, "c2", "b2", "d2")
	if len(reasons) != 1 || !strings.Contains(reasons[0], "security") {
		t.Fatalf("an invited scope with no specialist approval blocks: %v", reasons)
	}
	// A specialist wait does not satisfy the scope.
	secWait := secApprove
	secWait.Round, secWait.Decision, secWait.Message = 3, "wait", "cannot judge"
	_, reasons = DeliveryReadiness([]Review{approve, inviteSec, secWait}, "c2", "b2", "d2")
	if len(reasons) != 1 {
		t.Fatalf("a specialist wait does not satisfy the invited scope: %v", reasons)
	}
	// A specialist approval bound to another candidate does not satisfy it.
	secOther := secApprove
	secOther.Head = "cOLD"
	_, reasons = DeliveryReadiness([]Review{approve, inviteSec, secOther}, "c2", "b2", "d2")
	if len(reasons) != 1 {
		t.Fatalf("a specialist approval bound to another candidate does not satisfy the scope: %v", reasons)
	}
	// A specialist approval bound to an object never substitutes for a Git
	// scope.
	secObject := secApprove
	secObject.Head, secObject.Base, secObject.Object, secObject.ObjectDigest = "", "", "design.md", "aa"
	_, reasons = DeliveryReadiness([]Review{approve, inviteSec, secObject}, "c2", "b2", "d2")
	if len(reasons) != 1 {
		t.Fatalf("an object specialist cannot satisfy a Git scope: %v", reasons)
	}
	// A consult invite never opens a requirement.
	invitePeer := inviteAt(2, "organize", ReviewAssignment{Member: "peer", Reviewer: "peerdef", Guidance: "gv", Kind: KindConsult})
	if _, reasons := DeliveryReadiness([]Review{approve, invitePeer}, "c2", "b2", "d2"); len(reasons) != 0 {
		t.Fatalf("a consult invite never adds a delivery gate: %v", reasons)
	}
	// Re-inviting the same scope demands a fresh approval after it, from
	// whoever the new invitation commissions; replacing the reviewer never
	// deletes the requirement.
	reinvite := inviteAt(4, "organize again", ReviewAssignment{Member: "sec2", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: "security"})
	_, reasons = DeliveryReadiness([]Review{approve, inviteSec, secApprove, reinvite}, "c2", "b2", "d2")
	if len(reasons) != 1 {
		t.Fatalf("a re-invited scope demands a fresh approval: %v", reasons)
	}
	sec2 := secApprove
	sec2.Round, sec2.Member, sec2.Invite = 5, "sec2", 4
	if _, reasons := DeliveryReadiness([]Review{approve, inviteSec, secApprove, reinvite, sec2}, "c2", "b2", "d2"); len(reasons) != 0 {
		t.Fatalf("the fresh approval satisfies the re-invited scope: %v", reasons)
	}
	// Several specialists commissioned for one scope stand together: any
	// formal veto or missing vote keeps the scope unmet, and the second
	// approval completes it.
	pair := inviteAt(2, "organize",
		ReviewAssignment{Member: "sec1", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: "security"},
		ReviewAssignment{Member: "sec2", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: "security"})
	ok1 := Review{Round: 3, Decision: "approve", Message: "scope holds", Kind: KindSpecialist, Invite: 2, Assigned: "security",
		Head: "c2", Base: "b2", Digest: "d2", Reviewer: "secdef", Guidance: "gv", Member: "sec1"}
	ok2 := ok1
	ok2.Round, ok2.Member = 4, "sec2"
	if _, reasons := DeliveryReadiness([]Review{approve, pair, ok1, ok2}, "c2", "b2", "d2"); len(reasons) != 0 {
		t.Fatalf("every commissioned specialist approving completes the scope: %v", reasons)
	}
	_, reasons = DeliveryReadiness([]Review{approve, pair, ok1}, "c2", "b2", "d2")
	if len(reasons) != 1 || !strings.Contains(reasons[0], `"sec2"`) {
		t.Fatalf("a missing specialist vote keeps the scope unmet: %v", reasons)
	}
	veto2 := ok2
	veto2.Round, veto2.Decision, veto2.Message = 4, "changes", "injection found"
	_, reasons = DeliveryReadiness([]Review{approve, pair, ok1, veto2}, "c2", "b2", "d2")
	if len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), `"sec2"`) {
		t.Fatalf("a formal veto from one specialist keeps the scope unmet: %v", reasons)
	}
	// An object scope binds the invited content digest at this issue
	// version: approval of the same content satisfies; a changed design or
	// a judgment under another issue version needs a fresh review.
	inviteArch := Review{Decision: DecisionInvite, Message: "review the design", Round: 2, Object: "design.md", ObjectDigest: "aa",
		Assignments: []ReviewAssignment{{Member: "arch", Reviewer: "archdef", Guidance: "gv", Kind: KindSpecialist, Scope: "architecture"}}}
	archApprove := Review{Round: 3, Decision: "approve", Message: "design holds", Kind: KindSpecialist, Invite: 2, Assigned: "architecture",
		Object: "design.md", ObjectDigest: "aa", Digest: "d2", Reviewer: "archdef", Guidance: "gv", Member: "arch"}
	if _, reasons := DeliveryReadiness([]Review{approve, inviteArch, archApprove}, "c2", "b2", "d2"); len(reasons) != 0 {
		t.Fatalf("the object scope binds its content digest: %v", reasons)
	}
	archNew := archApprove
	archNew.ObjectDigest = "bb"
	_, reasons = DeliveryReadiness([]Review{approve, inviteArch, archNew}, "c2", "b2", "d2")
	if len(reasons) != 1 {
		t.Fatalf("a changed design does not satisfy the invited object scope: %v", reasons)
	}
	archOldReq := archApprove
	archOldReq.Digest = "d1"
	_, reasons = DeliveryReadiness([]Review{approve, inviteArch, archOldReq}, "c2", "b2", "d2")
	if len(reasons) != 1 {
		t.Fatalf("a specialist judgment under another issue version does not satisfy the scope: %v", reasons)
	}
}

// TestDeliveryReadinessUnits: one invitation's conclusions stand together —
// the invited delivery reviewers stand or fall together, a summary-only
// changes or wait vetoes the unit's approvals whichever side of them it
// lands on, a member that never concluded is a missing vote, a two-reviewer
// unit stands on two approvals while a single invited reviewer keeps the
// old single-approval rule, a same-unit disagreement keeps the finding
// open, and a later independent re-review decides again.
func TestDeliveryReadinessUnits(t *testing.T) {
	invite := inviteAt(1, "organize",
		ReviewAssignment{Member: "a", Reviewer: "x", Guidance: "gv"},
		ReviewAssignment{Member: "b", Reviewer: "x", Guidance: "gv"})
	// Two invited delivery reviewers, two approvals of the complete
	// candidate: the unit publishes with its latest approval.
	aOK, bOK := invitedConcl(2, 1, "a", "approve", "ok"), invitedConcl(3, 1, "b", "approve", "fine")
	rec, reasons := DeliveryReadiness([]Review{invite, aOK, bOK}, "c", "b", "d")
	if len(reasons) != 0 || rec.Round != 3 {
		t.Fatalf("two approvals of the complete candidate publish the unit: %+v %v", rec, reasons)
	}
	// One approval alone cannot publish a two-reviewer unit: the missing
	// vote is a block, not a silent pass.
	_, reasons = DeliveryReadiness([]Review{invite, aOK}, "c", "b", "d")
	if len(reasons) != 1 || !strings.Contains(reasons[0], "not concluded") {
		t.Fatalf("a two-reviewer unit needs both votes: %v", reasons)
	}
	// A summary-only wait vetoes whichever side of the approval it lands
	// on — there are no findings to weigh, the verdict alone blocks.
	bWait := invitedConcl(2, 1, "b", "wait", "cannot judge yet")
	_, reasons = DeliveryReadiness([]Review{invite, aOK, bWait}, "c", "b", "d")
	if len(reasons) != 1 || !strings.Contains(reasons[0], "same invitation") {
		t.Fatalf("a summary-only wait is not offset by the unit's approval: %v", reasons)
	}
	_, reasons = DeliveryReadiness([]Review{invite, bWait, aOK}, "c", "b", "d")
	if len(reasons) != 1 || !strings.Contains(reasons[0], "same invitation") {
		t.Fatalf("the wait blocks before the approvals as well as after: %v", reasons)
	}
	// An independent re-review after the unit supersedes the veto.
	standalone := Review{Round: 4, Decision: "approve", Message: "re-reviewed", Head: "c", Base: "b", Digest: "d", Reviewer: "review", Guidance: "gv"}
	rec, reasons = DeliveryReadiness([]Review{invite, bWait, aOK, standalone}, "c", "b", "d")
	if len(reasons) != 0 || rec.Round != 4 {
		t.Fatalf("an independent re-review decides after the unit: %+v %v", rec, reasons)
	}
	// Same-unit conflict on one finding: open survives resolved.
	fOpen := invitedConcl(2, 1, "a", "changes", "races")
	fOpen.Findings = []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "races on close"}}
	fResolved := invitedConcl(3, 1, "b", "approve", "fine")
	fResolved.Findings = []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "races on close", Status: StatusResolved, Basis: "looks fine to me"}}
	state := ReplayFindings([]Review{invite, fOpen, fResolved})
	if f := state["F1"]; f.Status != StatusOpen {
		t.Fatalf("a same-unit resolved never cancels the unit's open: %+v", f)
	}
	_, reasons = DeliveryReadiness([]Review{invite, fOpen, fResolved}, "c", "b", "d")
	found := false
	for _, r := range reasons {
		if strings.Contains(r, "F1") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the conflicted finding gates the delivery: %v", reasons)
	}
	// A later independent re-review overturning it with basis unblocks.
	independent := Review{Round: 4, Decision: "approve", Message: "re-checked", Head: "c", Base: "b", Digest: "d", Reviewer: "review", Guidance: "gv",
		Findings: []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "races on close", Status: StatusOverturned, Basis: "the lock is taken on every path"}}}
	rec, reasons = DeliveryReadiness([]Review{invite, fOpen, fResolved, independent}, "c", "b", "d")
	if len(reasons) != 0 || rec.Round != 4 {
		t.Fatalf("an independent re-review with basis retires the conflict: %+v %v", rec, reasons)
	}
	// A single invited reviewer keeps the old single-approval semantics.
	solo := inviteAt(1, "organize", ReviewAssignment{Member: "a", Reviewer: "x", Guidance: "gv"})
	rec, reasons = DeliveryReadiness([]Review{solo, invitedConcl(2, 1, "a", "approve", "ok")}, "c", "b", "d")
	if len(reasons) != 0 || rec.Round != 2 {
		t.Fatalf("a single invited reviewer approves alone: %+v %v", rec, reasons)
	}
	// Conclusions answering an invitation the history does not record can
	// never publish; the reason names the missing organization.
	orphan := invitedConcl(2, 7, "a", "approve", "ok")
	_, reasons = DeliveryReadiness([]Review{orphan}, "c", "b", "d")
	if len(reasons) != 1 || !strings.Contains(reasons[0], "invitation round 7") {
		t.Fatalf("a conclusion without its recorded invitation cannot publish: %v", reasons)
	}
	// An approval binding another candidate is never reused for this one.
	old := Review{Round: 1, Decision: "approve", Message: "old", Head: "cA", Base: "b", Digest: "d", Reviewer: "x", Guidance: "gv"}
	if _, reasons := DeliveryReadiness([]Review{old}, "cB", "b", "d"); len(reasons) != 1 || !strings.Contains(reasons[0], "never reused") {
		t.Fatalf("a prior approval of other work is refused: %v", reasons)
	}
}

// TestInvitationOfAndSnapshot: a conclusion can only answer an invitation
// the history actually records at that round, and the reviewers of one
// invitation all judge the snapshot recorded before it — never a
// co-member's conclusion that landed after.
func TestInvitationOfAndSnapshot(t *testing.T) {
	invite := inviteAt(2, "organize",
		ReviewAssignment{Member: "a", Reviewer: "x", Guidance: "gv"},
		ReviewAssignment{Member: "b", Reviewer: "x", Guidance: "gv"})
	rounds := []Review{
		{Round: 1, Decision: "changes", Message: "earlier", Reviewer: "x", Guidance: "gv"},
		invite,
		invitedConcl(3, 2, "a", "approve", "a approves"),
	}
	if inv := InvitationOf(rounds, 2); inv == nil || len(inv.Assignments) != 2 {
		t.Fatalf("the invitation event is found at its recorded round: %+v", inv)
	}
	if inv := InvitationOf(rounds, 3); inv != nil {
		t.Fatalf("a conclusion is not an invitation: %+v", inv)
	}
	if inv := InvitationOf(rounds, 1); inv != nil {
		t.Fatalf("a round without an invitation is not an invitation: %+v", inv)
	}
	if inv := InvitationOf(rounds, 9); inv != nil {
		t.Fatalf("a round the history does not record is not an invitation: %+v", inv)
	}
	snap := SnapshotBefore(rounds, 2)
	if len(snap) != 1 || snap[0].Round != 1 {
		t.Fatalf("the unit judges the snapshot before its invitation: %+v", snap)
	}
	if SnapshotBefore(rounds, 0) != nil {
		t.Fatal("no invitation, no snapshot boundary")
	}
}

// TestInviteValidation: the invitation is one atomic record —
// DecisionInvite with one assignment per invited reviewer — that states no
// judgment and binds the review organization. An old per-reviewer
// invitation (a record with no decision at all) is refused outright, so an
// old Server can never misread the new format and the new contract never
// mistakes an old draft for an invitation. Conclusions answer their
// recorded invitation and never organize.
func TestInviteValidation(t *testing.T) {
	invite := inviteAt(1, "organize",
		roster(
			ReviewAssignment{Member: "sec", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: "security"},
			ReviewAssignment{Member: "peer", Reviewer: "peerdef", Guidance: "gv", Kind: KindConsult},
		)...)
	if err := invite.Validate(); err != nil {
		t.Fatalf("an atomic invitation binding its whole roster is valid: %v", err)
	}
	noRoster := invite
	noRoster.Assignments = nil
	if err := noRoster.Validate(); err == nil || !strings.Contains(err.Error(), "invitation binds its reviewers") {
		t.Fatalf("an invitation binds at least one reviewer: %v", err)
	}
	noScope := invite
	noScope.Assignments = roster(ReviewAssignment{Member: "sec", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: " "})
	if err := noScope.Validate(); err == nil || !strings.Contains(err.Error(), "scope") {
		t.Fatalf("a specialist assignment names its formal scope: %v", err)
	}
	twice := invite
	twice.Assignments = roster(
		ReviewAssignment{Member: "sec", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: "security"},
		ReviewAssignment{Member: "sec", Reviewer: "peerdef", Guidance: "gv", Kind: KindConsult})
	if err := twice.Validate(); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("one member id per reviewer of a batch: %v", err)
	}
	withFindings := invite
	withFindings.Findings = []Finding{{ID: "F1", Severity: SeverityBlocker, Title: "x"}}
	if err := withFindings.Validate(); err == nil || !strings.Contains(err.Error(), "findings") {
		t.Fatalf("an invitation states no findings: %v", err)
	}
	for _, tc := range []struct {
		name, want string
		set        func(*Review)
	}{
		{"record-level kind", "kind inside its assignments", func(r *Review) { r.Kind = KindSpecialist }},
		{"record-level member", "assignments name the reviewers", func(r *Review) { r.Member = "sec" }},
		{"record-level reviewer", "definition and guidance version inside its assignments", func(r *Review) { r.Reviewer, r.Guidance = "secdef", "gv" }},
		{"record-level scope", "formal scope inside its assignments", func(r *Review) { r.Scope, r.Assigned = "security", "security" }},
	} {
		mutated := invite
		tc.set(&mutated)
		if err := mutated.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s on an invitation lives inside its assignments: %v", tc.name, err)
		}
	}
	brief := invite
	brief.Message = "  "
	if err := brief.Validate(); err == nil || !strings.Contains(err.Error(), "brief") {
		t.Fatalf("an invitation states the brief the roster was invited with: %v", err)
	}
	noRound := invite
	noRound.Round = 0
	if err := noRound.Validate(); err == nil || !strings.Contains(err.Error(), "round") {
		t.Fatalf("an invitation event carries its program-assigned round: %v", err)
	}
	noCandidate := invite
	noCandidate.Digest = ""
	if err := noCandidate.Validate(); err == nil || !strings.Contains(err.Error(), "candidate") {
		t.Fatalf("a candidate invitation binds head, baseline and issue version: %v", err)
	}
	object := invite
	object.Head, object.Base = "", ""
	object.Object, object.ObjectDigest = "design.md", "aa"
	if err := object.Validate(); err != nil {
		t.Fatalf("an object invitation binds the archived content: %v", err)
	}
	objectGit := object
	objectGit.Head = "c"
	if err := objectGit.Validate(); err == nil || !strings.Contains(err.Error(), "archived object") {
		t.Fatalf("an object invitation binds no Git candidate: %v", err)
	}
	bogus := invite
	bogus.Assignments = roster(
		ReviewAssignment{Member: "sec", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: "security"},
		ReviewAssignment{Member: "peer", Reviewer: "peerdef", Guidance: "gv", Kind: "vote"})
	if err := bogus.Validate(); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("an unknown kind is refused: %v", err)
	}
	for _, reserved := range []string{"lead", "review"} {
		poach := invite
		poach.Assignments = roster(ReviewAssignment{Member: reserved, Reviewer: "secdef", Guidance: "gv", Kind: KindConsult})
		if err := poach.Validate(); err == nil || !strings.Contains(err.Error(), "reserved or unsafe") {
			t.Fatalf("a reserved participant name is never commissionable: %q %v", reserved, err)
		}
	}
	stale := Review{Decision: "", Kind: KindSpecialist, Message: "organize", Round: 1, Member: "sec", Scope: "security", Reviewer: "secdef", Guidance: "gv"}
	if err := stale.Validate(); err == nil || !strings.Contains(err.Error(), "decision") {
		t.Fatalf("a record with no decision is not an invitation: %v", err)
	}
	concl := Review{Round: 2, Decision: "approve", Message: "ok", Kind: KindSpecialist, Reviewer: "secdef", Guidance: "gv", Member: "sec"}
	if err := concl.Validate(); err == nil || !strings.Contains(err.Error(), "invitation") {
		t.Fatalf("a specialist conclusion carries its invitation round: %v", err)
	}
	concl.Invite = 1
	if err := concl.Validate(); err != nil {
		t.Fatalf("the invited conclusion is valid: %v", err)
	}
	concl.Assignments = invite.Assignments
	if err := concl.Validate(); err == nil || !strings.Contains(err.Error(), "organizes nobody") {
		t.Fatalf("a conclusion never organizes: %v", err)
	}
	concl.Assignments = nil
	concl.Kind, concl.Invite, concl.Assigned = "", 0, "security"
	if err := concl.Validate(); err == nil || !strings.Contains(err.Error(), "assigned scope") {
		t.Fatalf("an assigned scope is bound by the invitation the conclusion answers: %v", err)
	}
	concl.Assigned, concl.Invite = "", 1
	concl.Member = ""
	if err := concl.Validate(); err == nil || !strings.Contains(err.Error(), "member") {
		t.Fatalf("an invited conclusion binds the member that made it: %v", err)
	}
}

// TestDeliveryReadinessPendingInvitation: a delivery-kind invitation the
// Lead records after an approval opens a review that must conclude — the
// approval it displaced never publishes over the pending group, whatever
// has answered so far stands as one unit, and the members that have not
// concluded are the missing votes the reasons name. A specialist or consult
// invitation opens no delivery review: the specialist scope gates through
// its own rule and consult never gates.
func TestDeliveryReadinessPendingInvitation(t *testing.T) {
	approve := Review{Round: 1, Decision: "approve", Message: "ok", Head: "c", Base: "b", Digest: "d", Reviewer: "x", Guidance: "gv"}
	// An unanswered delivery invitation supersedes the earlier approval:
	// every invited member is reported as a missing vote.
	invite := inviteAt(2, "organize",
		ReviewAssignment{Member: "a", Reviewer: "x", Guidance: "gv"},
		ReviewAssignment{Member: "b", Reviewer: "x", Guidance: "gv"})
	_, reasons := DeliveryReadiness([]Review{approve, invite}, "c", "b", "d")
	if len(reasons) != 2 || !strings.Contains(reasons[0], `"a"`) || !strings.Contains(reasons[1], `"b"`) {
		t.Fatalf("a pending group blocks the displaced approval with the missing votes named: %v", reasons)
	}
	// One member's approval does not publish the pending unit: the other is
	// still a missing vote.
	_, reasons = DeliveryReadiness([]Review{approve, invite, invitedConcl(3, 2, "a", "approve", "ok")}, "c", "b", "d")
	if len(reasons) != 1 || !strings.Contains(reasons[0], `"b"`) {
		t.Fatalf("a partial unit still awaits its missing vote: %v", reasons)
	}
	// A summary-only wait inside the unit vetoes beside the missing vote.
	_, reasons = DeliveryReadiness([]Review{approve, invite, invitedConcl(3, 2, "a", "wait", "cannot judge")}, "c", "b", "d")
	if len(reasons) != 2 || !strings.Contains(strings.Join(reasons, "; "), "same invitation") {
		t.Fatalf("the wait and the missing vote block together: %v", reasons)
	}
	// When the whole unit has concluded, its approvals publish and the
	// displaced approval is gone.
	rec, reasons := DeliveryReadiness([]Review{approve, invite,
		invitedConcl(3, 2, "a", "approve", "ok"), invitedConcl(4, 2, "b", "approve", "fine")}, "c", "b", "d")
	if len(reasons) != 0 || rec.Round != 4 {
		t.Fatalf("the concluded unit publishes: %+v %v", rec, reasons)
	}
	// A specialist invitation opens no delivery review: the approval stands
	// and the unmet scope is the only reason.
	specInvite := inviteAt(2, "organize",
		ReviewAssignment{Member: "sec", Reviewer: "secdef", Guidance: "gv", Kind: KindSpecialist, Scope: "security"})
	_, reasons = DeliveryReadiness([]Review{approve, specInvite}, "c", "b", "d")
	if len(reasons) != 1 || !strings.Contains(reasons[0], "security") {
		t.Fatalf("a pending specialist scope gates without displacing the approval: %v", reasons)
	}
	// A consult invitation never gates at all.
	peerInvite := inviteAt(2, "organize",
		ReviewAssignment{Member: "peer", Reviewer: "peerdef", Guidance: "gv", Kind: KindConsult})
	if _, reasons := DeliveryReadiness([]Review{approve, peerInvite}, "c", "b", "d"); len(reasons) != 0 {
		t.Fatalf("a pending consult never blocks: %v", reasons)
	}
}
