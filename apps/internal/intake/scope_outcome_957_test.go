package intake

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// Typed round-scope disposition (#957): the Intake half of the contract with
// the Connector's durable ActiveScope. A round with no emitted outcome keeps
// the carried scope for free; an explicit deferral or contradiction is typed
// only after the isolated confirming verifier agrees; a produced scope is
// echoed byte-identically as ScopeReplaced.

func carried957Scope(t *testing.T) *dialog.ProposalScope {
	return &dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{
		jsonItem(t, scopeWorkbenchItem("", "")),
		jsonItem(t, scopeOpsItem("workbench")),
	}}
}

// An ordinary follow-up question over a carried scope emits no outcome and
// costs no extra model invocation: absence of the outcome is the keep signal,
// so the Connector keeps its exact scope and start entry unchanged.
func TestScopeFollowUpQuestionEmitsNoOutcome(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\nprintf '%s' \"$prompt\" > \"$PROMPT_DUMP\"\nprintf '%s' '训练这个模型大概要花多少钱？'\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-keep-round",
		dialog.Message{ID: "m-keep", Role: "user", Text: "顺带问一下，这套方案成本大概多少？"})
	q.ProposalScope = carried957Scope(t)
	t.Setenv("PROMPT_DUMP", dump)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Scope != nil {
		t.Fatalf("an ordinary follow-up must emit no typed outcome: %+v", resp.Scope)
	}
	if resp.Draft != nil || resp.Reuse != "" || resp.Conflict != "" {
		t.Fatalf("an ordinary follow-up must not write: %+v", resp)
	}
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	if !strings.Contains(prompt, "Pending Scope (v1, background context): 2 items") {
		t.Fatalf("the carried scope must stay in the discussion context: %s", prompt)
	}
	if strings.Contains(prompt, "Judge only whether") {
		t.Fatalf("an unmarked follow-up must not pay the isolated verifier round: %s", prompt)
	}
}

// A marked explicit deferral takes effect only when the isolated verifier
// confirms: the typed Paused outcome carries no scope echo (the Connector
// pauses its stored exact scope) and nothing is written.
func TestScopePauseConfirmedByVerifier(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Judge only whether\"*)\n")
	payload := issueTestRPC(t, 9, "cv_scope_disposition", `{"disposition":"paused"}`)
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' '好的，先暂停。'\n    ;;\n")
	b.WriteString("  *\"Pending Scope\"*)\n")
	payload = issueTestRPC(t, 8, "cv_scope_change", `{"disposition":"paused"}`)
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' '那我们先缓一缓，不要开工。'\n    ;;\n  *)\n    printf '%s' '好的。'\n    ;;\nesac\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-pause",
		dialog.Message{ID: "m-pause", Role: "user", Text: "先别开工，等预算确认了再说"})
	q.ProposalScope = carried957Scope(t)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopePaused || resp.Scope.Scope != nil || resp.Scope.Authorized {
		t.Fatalf("confirmed deferral must emit Paused with no scope echo: %+v", resp.Scope)
	}
	if !resp.Scope.Valid() {
		t.Fatalf("paused outcome must stay valid: %+v", resp.Scope)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a deferral must never write: %+v", creates)
	}
}

// An explicit contradiction of the agreed requirement emits ScopeInvalid
// after independent confirmation, with no scope and no write.
func TestScopeInvalidatedConfirmedByVerifier(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Judge only whether\"*)\n")
	payload := issueTestRPC(t, 9, "cv_scope_disposition", `{"disposition":"invalidated"}`)
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' '明白了，重新梳理。'\n    ;;\n")
	b.WriteString("  *\"Pending Scope\"*)\n")
	payload = issueTestRPC(t, 8, "cv_scope_change", `{"disposition":"invalidated"}`)
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' '不对，我说的不是这个需求，这两个方向都要推翻。'\n    ;;\n  *)\n    printf '%s' '好的。'\n    ;;\nesac\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-invalid",
		dialog.Message{ID: "m-inv", Role: "user", Text: "不对，我说的不是这个需求，方向变了"})
	q.ProposalScope = carried957Scope(t)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeInvalid || resp.Scope.Scope != nil || resp.Scope.Authorized {
		t.Fatalf("confirmed contradiction must emit invalidated with no scope: %+v", resp.Scope)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("an invalidation must never write: %+v", creates)
	}
}

// A candidate marker the isolated verifier does not confirm emits nothing:
// the carried scope stays exactly as the Connector stored it.
func TestScopeCandidateUnconfirmedEmitsNothing(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Judge only whether\"*)\n    printf '%s' '继续讨论。'\n    ;;\n")
	b.WriteString("  *\"Pending Scope\"*)\n")
	payload := issueTestRPC(t, 8, "cv_scope_change", `{"disposition":"paused"}`)
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' '要不先等等？算了，你们看着办。'\n    ;;\n  *)\n    printf '%s' '好的。'\n    ;;\nesac\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-unconfirmed",
		dialog.Message{ID: "m-unf", Role: "user", Text: "要不先等等？算了，继续吧"})
	q.ProposalScope = carried957Scope(t)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Scope != nil {
		t.Fatalf("an unconfirmed candidate must emit no outcome: %+v", resp.Scope)
	}
}

// Same name, different goal: a submission that reuses a prior item's title
// over a different local_id and body can never cover that item. A bare click
// is refused with the preserved scope and writes nothing.
func TestScopeSameTitleDifferentGoalClickRefused(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(
			`{"local_id":"renamed","title":"拆分工作台改造","body":"## Goal\n- 完全不同的目标"}`,
			scopeOpsItem("renamed"))},
	}, "已提交。")
	h := issueTestHandler(t, srv, script)
	q := startRequest("scope-twin-click")
	q.ProposalScope = carried957Scope(t)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a same-title different-goal carry must not pass the click guard: %+v", creates)
	}
	if resp.Scope != nil || resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("the refusal must preserve the prior scope and emit no outcome: %+v", resp)
	}
	if resp.Question == "" || strings.Contains(resp.Question, "已提交") {
		t.Fatalf("the click must be refused with the preserved-scope refusal: %q", resp.Question)
	}
}

// A synonymous rename keeps matching through the exact local_id: a click
// carrying the same items under reworded titles passes the guard and follows
// the existing single-item authorized create path unchanged.
func TestScopeSynonymRenameClickProceeds(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(
			`{"local_id":"workbench","title":"工作台改造（同义改名）","body":"## Goal\n- 工作台拆分"}`,
			`{"local_id":"ops","title":"运维区改造（同义改名）","body":"## Goal\n- 运维区拆分","depends_on":["workbench"]}`)},
	}, "已提交。")
	h := issueTestHandler(t, srv, script)
	q := startRequest("scope-rename-click")
	q.ProposalScope = carried957Scope(t)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	creates := backend.createLog()
	if len(creates) != 0 {
		t.Fatalf("group writes stay on the Connector: creates=%+v", creates)
	}
	// Guard passed: the refusal is the group-pending message, never a
	// shrink/extra refusal, and the identical carry emits no outcome.
	if !strings.Contains(resp.Question, "整组建单的执行通道尚未开通") {
		t.Fatalf("a synonymous rename via local_id must pass the guard: resp=%+v", resp)
	}
	if resp.Scope != nil {
		t.Fatalf("an identical carried scope (renamed titles) must emit no outcome: %+v", resp.Scope)
	}
}

// A produced scope is echoed byte-identically as ScopeReplaced: the same
// object backs the response's ProposalScope card field and the typed outcome
// the Connector durably binds.
func TestScopeProducedPreviewEmitsReplaced(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "这是双方说定的范围预览。")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-replace",
		dialog.Message{ID: "m-prev", Role: "user", Text: "给我预览一下这两项"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Scope == nil || resp.ProposalScope == nil {
		t.Fatalf("a produced scope must carry both the card field and the typed outcome: %+v", resp)
	}
	if resp.Scope.Disposition != dialog.ScopeReplaced || resp.Scope.Authorized {
		t.Fatalf("a preview is a replacement, never an authorization: %+v", resp.Scope)
	}
	// The response travels over HTTP, so identity is by value: the outcome
	// scope must equal the card field byte for byte.
	if !reflect.DeepEqual(*resp.Scope.Scope, *resp.ProposalScope) {
		t.Fatalf("the outcome scope must equal the object the cards render: %+v vs %+v", resp.Scope.Scope, resp.ProposalScope)
	}
	if resp.ProposalScope.Version < 1 || resp.ProposalScope.IssueDigest == "" {
		t.Fatalf("a materialized replacement must be confirmable: %+v", resp.ProposalScope)
	}
}
