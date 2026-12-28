package connector

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Wave-1 contract compatibility for #957: the new declarations must survive
// a persisted-state round trip and leave legacy state files (fields absent)
// reading as nil/empty.

func scope957Fixture() (ActiveScope, StartGroup) {
	as := ActiveScope{
		Round: "round-1",
		Scope: dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{
			{LocalID: "workbench", Title: "T1", Body: "B1", DependsOn: []string{"ops"}},
			{LocalID: "ops", Title: "T2", Body: "B2", Duplicates: []dialog.Duplicate{{ID: "9", Title: "旧工单"}}, Decision: dialog.ProposalDecisionReuse, Reuse: "9"},
		}},
	}
	sg := StartGroup{
		ID: "g1", Round: "round-1", Revision: 3, Phase: RoundRunning,
		Reason: "中断：第二项写入结果不明",
		Items: []ScopeItemOutcome{
			{LocalID: "workbench", Key: "workbench", State: protocol.DeskItemReleased, IssueID: "42", DependsOn: []string{"ops"}},
			{LocalID: "ops", Key: "ops", State: protocol.DeskItemReused, IssueID: "9", Reused: true},
			{LocalID: "extra", Key: "extra", State: protocol.DeskItemCreated, IssueID: "43", Withdrawn: true},
		},
		UpdatedAt: time.Unix(1700000000, 0).UTC(),
	}
	return as, sg
}

func TestScope957StateRoundTrip(t *testing.T) {
	as, sg := scope957Fixture()
	c := conversation{ID: "c1", ActiveScope: &as, StartGroups: []StartGroup{sg}}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back conversation
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.ActiveScope == nil || back.ActiveScope.Round != "round-1" ||
		len(back.ActiveScope.Scope.Items) != 2 || back.ActiveScope.Scope.Items[0].LocalID != "workbench" {
		t.Fatalf("active scope did not survive: %+v", back.ActiveScope)
	}
	if err := back.ActiveScope.Scope.Validate(); err != nil {
		t.Fatalf("carried scope must stay valid: %v", err)
	}
	if len(back.StartGroups) != 1 {
		t.Fatalf("start groups did not survive: %+v", back.StartGroups)
	}
	g := back.StartGroups[0]
	if g.Revision != 3 || g.Phase != RoundRunning || len(g.Items) != 3 {
		t.Fatalf("group receipt wrong: %+v", g)
	}
	// Partial/interrupted counts: 2 of 3 items confirmed, only 1 released;
	// the withdrawn created item counts as neither.
	if got := g.CountCreated(); got != 2 {
		t.Fatalf("CountCreated = %d, want 2", got)
	}
	if got := g.CountReleased(); got != 1 {
		t.Fatalf("CountReleased = %d, want 1", got)
	}
}

func TestScope957LegacyStateUnaffected(t *testing.T) {
	// A state file written before #957 has neither field; it must read as
	// no active scope and no groups, and must not gain them on a round trip.
	var legacy conversation
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back conversation
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if back.ActiveScope != nil || len(back.StartGroups) != 0 {
		t.Fatalf("legacy state must stay empty: %+v", back)
	}
}

func TestScopeOutcomeValidity(t *testing.T) {
	one := dialog.ProposalScope{Items: []dialog.Proposal{{LocalID: "a", Title: "T", Body: "B"}}}
	cases := []struct {
		name string
		o    dialog.ScopeOutcome
		ok   bool
	}{
		{"kept with scope", dialog.ScopeOutcome{Disposition: dialog.ScopeKept, Scope: &one}, true},
		{"kept without scope", dialog.ScopeOutcome{Disposition: dialog.ScopeKept}, false},
		{"invalid without scope", dialog.ScopeOutcome{Disposition: dialog.ScopeInvalid}, true},
		{"invalid never authorizes", dialog.ScopeOutcome{Disposition: dialog.ScopeInvalid, Authorized: true}, false},
		{"paused keeps scope", dialog.ScopeOutcome{Disposition: dialog.ScopePaused, Scope: &one}, true},
		{"unknown disposition", dialog.ScopeOutcome{Disposition: "mystery", Scope: &one}, false},
		{"authorized needs valid scope", dialog.ScopeOutcome{Disposition: dialog.ScopeReplaced, Scope: &dialog.ProposalScope{}, Authorized: true}, false},
	}
	for _, tc := range cases {
		if got := tc.o.Valid(); got != tc.ok {
			t.Fatalf("%s: Valid = %v, want %v", tc.name, got, tc.ok)
		}
	}
}
