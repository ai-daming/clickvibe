package intake

import (
	"reflect"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// Joint duplicate-resolution handoff shape (#957): completing one prior
// undecided duplicate decision on actual scoped text changes what would be
// written, so it must reach the Connector as ScopeReplaced carrying the
// freshly materialized exact scope. A Kept payload differing from the
// stored scope is refused there with the stored scope untouched, which
// would silently discard the user's choice — this file pins the Intake
// half of that contract.

// carriedDupScope is the stored scope of a conversation whose workbench item
// still has an undecided duplicate candidate (#100).
func carriedDupScope(t *testing.T) *dialog.ProposalScope {
	t.Helper()
	return &dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{
		jsonItem(t, scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, "")),
		jsonItem(t, scopeOpsItem("workbench")),
	}}
}

// An explicit start after the duplicate clarification hands off the
// completed scope as an authorized replacement: the filled-in decision
// reaches the Connector durably, nothing is written on the Intake side, and
// the outcome scope is the same object the cards render.
func TestScope957DupFillStartHandsOffReplaced(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "工作台小改", "已有的工作台改动"))
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(
			scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, "reuse"),
			scopeOpsItem("workbench"))},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	q := startRequest("scope-957-dupfill-start")
	q.ProposalScope = carriedDupScope(t)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("group writes stay on the Connector: creates=%+v", creates)
	}
	if resp.Scope == nil || !resp.Scope.Authorized || resp.Scope.Disposition != dialog.ScopeReplaced {
		t.Fatalf("a decision-fill start must hand off as an authorized replacement: %+v", resp.Scope)
	}
	filled := resp.Scope.Scope
	if filled == nil || len(filled.Items) != 2 {
		t.Fatalf("the replacement must be the complete scope: %+v", filled)
	}
	if filled.Items[0].Decision != dialog.ProposalDecisionReuse || filled.Items[0].Reuse != "100" {
		t.Fatalf("the user's choice must be recorded durably: %+v", filled.Items[0])
	}
	if filled.Items[0].RequestID == "" || filled.Items[1].RequestID == "" {
		t.Fatalf("the replacement must stay materialized with create keys: %+v", filled)
	}
	if !reflect.DeepEqual(*resp.Scope.Scope, *resp.ProposalScope) {
		t.Fatalf("the outcome scope must equal the object the cards render: %+v vs %+v", resp.Scope.Scope, resp.ProposalScope)
	}
	if err := filled.Validate(); err != nil {
		t.Fatalf("the handed-off scope must stay structurally valid: %v", err)
	}
}

// A plain reply that completes the duplicate clarification (no start) also
// produces a confirmable replacement preview with the decision filled in,
// so the Connector's stored scope learns the choice before any start entry
// is claimed; nothing is written.
func TestScope957DupFillReplyEmitsReplacedPreview(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "工作台小改", "已有的工作台改动"))
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(
			scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, "reuse"),
			scopeOpsItem("workbench"))},
	}, "好的，工作台沿用已有工单。")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-957-dupfill-reply",
		dialog.Message{ID: "m-dupfill", Role: "user", Text: "用已有的 #100 那个"})
	q.ProposalScope = carriedDupScope(t)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a clarification reply must not write: creates=%+v", creates)
	}
	if resp.Scope == nil || resp.Scope.Authorized || resp.Scope.Disposition != dialog.ScopeReplaced {
		t.Fatalf("a decision-fill reply must replace the stored undecided scope: %+v", resp.Scope)
	}
	if resp.ProposalScope == nil || resp.ProposalScope.Version < 1 ||
		resp.ProposalScope.Items[0].Decision != dialog.ProposalDecisionReuse ||
		resp.ProposalScope.Items[0].Reuse != "100" {
		t.Fatalf("the preview must carry the filled-in decision: %+v", resp.ProposalScope)
	}
	if !reflect.DeepEqual(*resp.Scope.Scope, *resp.ProposalScope) {
		t.Fatalf("the outcome scope must equal the preview byte for byte: %+v vs %+v", resp.Scope.Scope, resp.ProposalScope)
	}
}

// An ordinary follow-up that resubmits the carried scope with every
// duplicate decision still undecided stays a kept round with the exact
// stored scope byte for byte — the clarification is still open and no new
// authorization exists.
func TestScope957StillUndecidedCarryStaysKept(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "工作台小改", "已有的工作台改动"))
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(
			scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, ""),
			scopeOpsItem("workbench"))},
	}, "这两项还是之前说的范围，工作台那项你想沿用还是新建？")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-957-undecided-carry",
		dialog.Message{ID: "m-undecided", Role: "user", Text: "再说一下这两项的范围"})
	q.ProposalScope = carriedDupScope(t)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	stored := carriedDupScope(t)
	if resp.Scope == nil || resp.Scope.Authorized || resp.Scope.Disposition != dialog.ScopeKept {
		t.Fatalf("an undecided carry must stay a kept round: %+v", resp.Scope)
	}
	if !reflect.DeepEqual(*resp.Scope.Scope, *stored) {
		t.Fatalf("the kept payload must be the exact stored scope byte for byte: %+v", resp.Scope.Scope)
	}
}
