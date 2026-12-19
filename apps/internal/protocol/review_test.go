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
