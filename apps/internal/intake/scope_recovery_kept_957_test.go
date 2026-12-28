package intake

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Recovery rounds (failed open-issue lookup or snapshot digest drift) must
// never install an unverified scope (#957 review F1): a prior durable scope
// is echoed byte-exact as kept (Version, digest binding and per-item
// request keys intact) so the existing authorized state survives, and with
// no prior scope no typed disposition is emitted at all so a fresh verified
// proposal can replace the attempted one next round. Recovery never
// authorizes and never writes.

func assertRecoveryKeptExact(t *testing.T, resp dialog.Response, carried *dialog.ProposalScope) {
	t.Helper()
	if resp.Scope == nil {
		t.Fatalf("a recovery round with a prior scope must echo the exact stored scope: %+v", resp)
	}
	if resp.Scope.Disposition != dialog.ScopeKept || resp.Scope.Authorized {
		t.Fatalf("recovery must be an unauthorized kept round: %+v", resp.Scope)
	}
	if resp.Scope.Scope == nil || resp.Scope.Scope.Version < 1 {
		t.Fatalf("the kept echo must carry the versioned stored scope, never a version-0 copy: %+v", resp.Scope.Scope)
	}
	if !reflect.DeepEqual(*resp.Scope.Scope, *carried) {
		t.Fatalf("the kept echo must be byte-exact against the stored scope:\n got %+v\nwant %+v", *resp.Scope.Scope, *carried)
	}
}

// A failed open-issue lookup on a capable submission round with no prior
// durable scope emits no typed disposition at all: nothing is installed,
// nothing is authorized, nothing is written, and a fresh verified proposal
// can replace the attempted scope on the retry round.
func TestScopeRecoveryLookupFailureNoPriorScopeInstallsNothing(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setFailListFrom("demo", 2) // prepare succeeds, the check lookup fails
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-recover-noprior",
		dialog.Message{ID: "m-recover", Role: "user", Text: "两区都要，先预览"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Scope != nil {
		t.Fatalf("a recovery round with no prior scope must not emit a disposition: %+v", resp.Scope)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("recovery must not write: %+v", creates)
	}
	if resp.ProposalScope == nil || resp.ProposalScope.Version != 0 || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("the scope content must survive as recoverable discussion context: %+v", resp.ProposalScope)
	}
	// The retry round over the real intake turn path: the open-issue lookup
	// succeeds, and the fresh verified proposal replaces the attempted one
	// through the normal preview round (ScopeReplaced, confirmable).
	backend.setFailListFrom("demo", 0)
	backend.setItems("demo", issueTestItem("101", "已有工单", "已有"))
	scriptOK := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "")
	hOK := issueTestHandler(t, srv, scriptOK)
	q2 := capableRequest("scope-recover-noprior",
		dialog.Message{ID: "m-retry", Role: "user", Text: "开工，两项一起建"})
	q2.Confirm = false
	resp2 := issueTestPostOK(t, hOK, issueTestToken, q2)
	if resp2.Scope == nil || resp2.Scope.Disposition != dialog.ScopeReplaced || resp2.Scope.Scope == nil || len(resp2.Scope.Scope.Items) != 2 {
		t.Fatalf("the retry round's fresh verified proposal must replace the attempted scope: %+v", resp2.Scope)
	}
}

// A failed open-issue lookup on a capable submission round over a carried
// prior scope keeps the exact stored scope executable: kept, unauthorized,
// version and per-item request keys intact, nothing written.
func TestScopeRecoveryLookupFailureKeepsExactCarriedScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setFailListFrom("demo", 2)
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-recover-carried",
		dialog.Message{ID: "m-recover", Role: "user", Text: "两区都要，先预览"})
	carried := carried957Scope(t)
	q.ProposalScope = carried
	resp := issueTestPostOK(t, h, issueTestToken, q)
	assertRecoveryKeptExact(t, resp, carried)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("recovery must not write: %+v", creates)
	}
	if !strings.Contains(resp.Question, "无法核对逐项查重结论") {
		t.Fatalf("the failure reason must stay actionable for the user: %+v", resp.Question)
	}
}

// Snapshot digest drift on a capable submission round over a carried prior
// scope keeps the exact stored scope: the conclusions are what needs
// rechecking, never the scope itself.
func TestScopeRecoveryDigestDriftKeepsExactCarriedScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	// First list call (cv_prepare_issue) sees an empty set; the scope check
	// then sees a changed set.
	backend.queueItems("demo", nil, []protocol.Item{issueTestItem("101", "新工单", "别人刚建的工单")})
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-recover-drift",
		dialog.Message{ID: "m-drift", Role: "user", Text: "两区都要，先预览"})
	carried := carried957Scope(t)
	q.ProposalScope = carried
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "changed" {
		t.Fatalf("digest drift must surface as a changed conflict: %+v", resp.Conflict)
	}
	assertRecoveryKeptExact(t, resp, carried)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("digest drift must not write: %+v", creates)
	}
}

func confirmRecoveryScope(t *testing.T, digest string) *dialog.ProposalScope {
	t.Helper()
	s := &dialog.ProposalScope{
		Version:     1,
		IssueDigest: digest,
		Items:       []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))},
	}
	for i := range s.Items {
		s.Items[i].RequestID = fmt.Sprintf("req-%d", i)
	}
	return s
}

// A failed open-issue lookup on a capable confirm round keeps the exact
// displayed scope byte-for-byte (Version, digest binding and request keys
// intact) so the user can retry the confirmation; nothing is written and
// recovery never fabricates a version-0 payload.
func TestConfirmScopeRecoveryLookupFailureKeepsExactDisplayedScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setFailListFrom("demo", 1) // every list call fails (1-based)
	script := issueTestToolScript(t, nil, "不会被调用")
	h := issueTestHandler(t, srv, script)
	scope := confirmRecoveryScope(t, "snap-digest")
	q := capableRequest("confirm-recover-fail")
	q.Confirm = true
	q.ProposalScope = scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	assertRecoveryKeptExact(t, resp, scope)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("recovery must not write: %+v", creates)
	}
	if !strings.Contains(resp.Question, "无法核对逐项查重结论") {
		t.Fatalf("the failure reason must stay actionable for the user: %+v", resp.Question)
	}
}

// Digest drift on a capable confirm round keeps the exact displayed scope
// byte-for-byte as a changed conflict: only the duplicate conclusions need
// rechecking, the confirmed scope itself survives untouched.
func TestConfirmScopeRecoveryDigestDriftKeepsExactDisplayedScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "已有工单", "已有"))
	script := issueTestToolScript(t, nil, "不会被调用")
	h := issueTestHandler(t, srv, script)
	scope := confirmRecoveryScope(t, "stale-digest")
	q := capableRequest("confirm-recover-drift")
	q.Confirm = true
	q.ProposalScope = scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "changed" {
		t.Fatalf("digest drift must surface as a changed conflict: %+v", resp.Conflict)
	}
	assertRecoveryKeptExact(t, resp, scope)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("digest drift must not write: %+v", creates)
	}
}
