package dialog

import (
	"encoding/json"
	"strings"
	"testing"
)

func validProposal(id string, deps ...string) Proposal {
	return Proposal{
		LocalID:   id,
		Title:     "工单 " + id,
		Body:      "## Goal\n- 完成 " + id,
		DependsOn: deps,
	}
}

func TestProposalScopeValidateValid(t *testing.T) {
	// Item order need not be topological; dependencies are local IDs only.
	scope := ProposalScope{Items: []Proposal{
		validProposal("ops", "workbench"),
		validProposal("workbench"),
	}}
	if err := scope.Validate(); err != nil {
		t.Fatalf("valid scope rejected: %v", err)
	}
	single := ProposalScope{Items: []Proposal{validProposal("only")}}
	if err := single.Validate(); err != nil {
		t.Fatalf("single-item scope rejected: %v", err)
	}
	// Independent items stay independent; a group scope does not require edges.
	independent := ProposalScope{Items: []Proposal{
		validProposal("first"), validProposal("second"),
	}}
	if err := independent.Validate(); err != nil {
		t.Fatalf("independent scope rejected: %v", err)
	}
}

func TestProposalScopeValidateRejectsMalformed(t *testing.T) {
	cases := []struct {
		name  string
		scope ProposalScope
	}{
		{"empty scope", ProposalScope{}},
		{"negative version", ProposalScope{Version: -1, Items: []Proposal{validProposal("a")}}},
		{"empty local id", ProposalScope{Items: []Proposal{validProposal("")}}},
		{"numeric local id", ProposalScope{Items: []Proposal{validProposal("123")}}},
		{"issue-number local id", ProposalScope{Items: []Proposal{validProposal("#123")}}},
		{"whitespace local id", ProposalScope{Items: []Proposal{validProposal("two words")}}},
		{"too long local id", ProposalScope{Items: []Proposal{validProposal(strings.Repeat("a", 65))}}},
		{"duplicate local id", ProposalScope{Items: []Proposal{
			validProposal("a"), validProposal("a"),
		}}},
		{"empty title", ProposalScope{Items: []Proposal{{
			LocalID: "a", Body: "body",
		}}}},
		{"empty body", ProposalScope{Items: []Proposal{{
			LocalID: "a", Title: "title",
		}}}},
		{"overlong title", ProposalScope{Items: []Proposal{{
			LocalID: "a", Title: strings.Repeat("题", maxTitleRunes+1), Body: "body",
		}}}},
		{"unknown dependency", ProposalScope{Items: []Proposal{
			validProposal("a", "missing"),
		}}},
		{"guessed hash issue number dependency", ProposalScope{Items: []Proposal{
			validProposal("a", "#42"),
		}}},
		{"guessed bare issue number dependency", ProposalScope{Items: []Proposal{
			validProposal("a", "42"),
		}}},
		{"cross-repo issue dependency", ProposalScope{Items: []Proposal{
			validProposal("a", "owner/repo#42"),
		}}},
		{"self dependency", ProposalScope{Items: []Proposal{
			validProposal("a", "a"),
		}}},
		{"duplicate dependency ref", ProposalScope{Items: []Proposal{
			validProposal("a", "b", "b"), validProposal("b"),
		}}},
		{"two-node cycle", ProposalScope{Items: []Proposal{
			validProposal("a", "b"), validProposal("b", "a"),
		}}},
		{"three-node cycle", ProposalScope{Items: []Proposal{
			validProposal("a", "c"), validProposal("b", "a"), validProposal("c", "b"),
		}}},
		{"missing duplicate candidate id", ProposalScope{Items: []Proposal{{
			LocalID: "a", Title: "t", Body: "b", Duplicates: []Duplicate{{Title: "相似"}},
		}}}},
		{"invalid decision", ProposalScope{Items: []Proposal{{
			LocalID: "a", Title: "t", Body: "b", Decision: "maybe",
		}}}},
		{"reuse id without reuse decision", ProposalScope{Items: []Proposal{{
			LocalID: "a", Title: "t", Body: "b", Reuse: "42",
		}}}},
		{"reuse decision missing id", ProposalScope{Items: []Proposal{{
			LocalID: "a", Title: "t", Body: "b", Decision: ProposalDecisionReuse,
			Duplicates: []Duplicate{{ID: "42", Title: "相似"}},
		}}}},
		{"reuse decision not a candidate", ProposalScope{Items: []Proposal{{
			LocalID: "a", Title: "t", Body: "b", Decision: ProposalDecisionReuse, Reuse: "99",
			Duplicates: []Duplicate{{ID: "42", Title: "相似"}},
		}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.scope.Validate(); err == nil {
				t.Fatalf("malformed scope accepted: %+v", tc.scope)
			}
		})
	}
}

func TestProposalScopePreservesPerItemDuplicateChoices(t *testing.T) {
	dup := Duplicate{ID: "42", Title: "已有工单"}
	scope := ProposalScope{
		Version:     3,
		IssueDigest: "digest",
		Items: []Proposal{
			{LocalID: "pending", Title: "待定", Body: "正文", Duplicates: []Duplicate{dup}},
			{LocalID: "reuse", Title: "沿用", Body: "正文", Duplicates: []Duplicate{dup},
				Decision: ProposalDecisionReuse, Reuse: dup.ID},
			{LocalID: "new", Title: "新建", Body: "正文", Duplicates: []Duplicate{dup},
				Decision: ProposalDecisionNew},
		},
	}
	if err := scope.Validate(); err != nil {
		t.Fatalf("scope with mixed duplicate decisions rejected: %v", err)
	}
	raw, err := json.Marshal(scope)
	if err != nil {
		t.Fatal(err)
	}
	var got ProposalScope
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Items[0].Decision != "" || got.Items[0].Reuse != "" {
		t.Fatalf("undecided item lost its pending duplicate candidates: %+v", got.Items[0])
	}
	if got.Items[1].Decision != ProposalDecisionReuse || got.Items[1].Reuse != "42" {
		t.Fatalf("confirmed reuse decision not preserved: %+v", got.Items[1])
	}
	if got.Items[2].Decision != ProposalDecisionNew || got.Items[2].Reuse != "" {
		t.Fatalf("confirmed new decision not preserved: %+v", got.Items[2])
	}
	// Candidates stay visible on every item, including decided ones.
	for i, item := range got.Items {
		if len(item.Duplicates) != 1 || item.Duplicates[0].ID != "42" {
			t.Fatalf("item %d lost duplicate candidate list: %+v", i, item.Duplicates)
		}
	}
}

func TestRequestProposalScopeCapability(t *testing.T) {
	legacy := Request{Pending: &Draft{Version: 1, Title: "t", Body: "b"}, Confirm: true, Ack: []string{"42"}}
	if legacy.SupportsProposalScope() {
		t.Fatal("legacy request without capability must not claim proposal-scope support")
	}
	if legacy.Supports("") || legacy.Supports(CapabilityProposalScope) {
		t.Fatal("undeclared capability accepted")
	}
	aware := Request{Capabilities: []string{CapabilityProposalScope}}
	if !aware.SupportsProposalScope() {
		t.Fatal("explicit proposal-scope capability not recognized")
	}
	if aware.Supports("other") {
		t.Fatal("unknown capability accepted")
	}
	// Existing single response/confirm fields survive JSON transport untouched.
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var back Request
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Pending == nil || back.Pending.Version != 1 || back.Pending.Title != "t" ||
		!back.Confirm || len(back.Ack) != 1 || back.Ack[0] != "42" ||
		back.ProposalScope != nil || back.SupportsProposalScope() {
		t.Fatalf("legacy request changed over JSON: %+v", back)
	}
}

func TestProposalScopeTransportRoundTrip(t *testing.T) {
	q := Request{
		Capabilities:  []string{CapabilityProposalScope},
		ProposalScope: &ProposalScope{Version: 2, IssueDigest: "snap", Items: []Proposal{validProposal("workbench")}},
	}
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	var qBack Request
	if err := json.Unmarshal(raw, &qBack); err != nil {
		t.Fatal(err)
	}
	if !qBack.SupportsProposalScope() || qBack.ProposalScope == nil || qBack.ProposalScope.Version != 2 ||
		len(qBack.ProposalScope.Items) != 1 || qBack.ProposalScope.Items[0].LocalID != "workbench" {
		t.Fatalf("request scope round-trip lost data: %+v", qBack)
	}
	if err := qBack.ProposalScope.Validate(); err != nil {
		t.Fatalf("round-tripped request scope invalid: %v", err)
	}

	resp := Response{
		Ready: true,
		ProposalScope: &ProposalScope{Version: 2, IssueDigest: "snap", Items: []Proposal{
			validProposal("workbench"), validProposal("ops", "workbench"),
		}},
	}
	raw, err = json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var respBack Response
	if err := json.Unmarshal(raw, &respBack); err != nil {
		t.Fatal(err)
	}
	if !respBack.Ready || respBack.Draft != nil || respBack.ProposalScope == nil ||
		len(respBack.ProposalScope.Items) != 2 {
		t.Fatalf("response scope round-trip lost data: %+v", respBack)
	}
	if err := respBack.ProposalScope.Validate(); err != nil {
		t.Fatalf("round-tripped response scope invalid: %v", err)
	}
}
