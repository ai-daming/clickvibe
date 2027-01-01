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
// the Connector's durable ActiveScope. Every capable round carries exactly
// one disposition; an ordinary round is kept for free (no verifier call), an
// explicit deferral or contradiction is typed only after the isolated
// confirming verifier agrees, and a genuinely new scope is echoed
// byte-identically as ScopeReplaced.

func carried957Scope(t *testing.T) *dialog.ProposalScope {
	return &dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{
		jsonItem(t, scopeWorkbenchItem("", "")),
		jsonItem(t, scopeOpsItem("workbench")),
	}}
}

// An ordinary follow-up question over a carried scope is kept with the exact
// stored scope and costs no extra model invocation: no cv_scope_change
// marker means no isolated verifier round, so the Connector keeps its exact
// scope and start entry unchanged.
func TestScopeFollowUpQuestionKeptWithoutVerifier(t *testing.T) {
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
	grantTestOutput(t, script, filepath.Dir(dump))
	resp := issueTestPostOK(t, h, issueTestToken, q)
	carried := carried957Scope(t)
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeKept || resp.Scope.Authorized ||
		!reflect.DeepEqual(*resp.Scope.Scope, *carried) {
		t.Fatalf("an ordinary follow-up must keep the exact stored scope: %+v", resp.Scope)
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
// confirms: the typed Paused outcome keeps the scope recoverable (the exact
// stored scope), never authorizes, and nothing is written.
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
	carried := carried957Scope(t)
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopePaused || resp.Scope.Authorized ||
		!reflect.DeepEqual(*resp.Scope.Scope, *carried) {
		t.Fatalf("confirmed deferral must emit Paused with the recoverable scope: %+v", resp.Scope)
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

// A candidate marker the isolated verifier does not confirm keeps the
// scope: the round is still typed as kept with the exact stored scope, so
// the carried scope and start entry stay exactly as the Connector stored
// them.
func TestScopeCandidateUnconfirmedKeepsScope(t *testing.T) {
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
	carried := carried957Scope(t)
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeKept || resp.Scope.Authorized ||
		!reflect.DeepEqual(*resp.Scope.Scope, *carried) {
		t.Fatalf("an unconfirmed candidate must keep the exact stored scope: %+v", resp.Scope)
	}
}

// Same name, different goal: a submission that reuses a prior item's title
// over a different local_id and body can never cover that item. A bare click
// is refused with the preserved scope; the click grants only the carried
// scope, so the exact stored scope and its start entry stay executable and
// nothing is written.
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
	carried := carried957Scope(t)
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeKept || resp.Scope.Authorized ||
		!reflect.DeepEqual(*resp.Scope.Scope, *carried) {
		t.Fatalf("the click refusal must keep the exact stored scope executable: %+v", resp.Scope)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("the refusal must preserve the prior scope and emit no outcome: %+v", resp)
	}
	if resp.Question == "" || strings.Contains(resp.Question, "已提交") {
		t.Fatalf("the click must be refused with the preserved-scope refusal: %q", resp.Question)
	}
}

// A synonymous rename keeps matching through the exact local_id: a click
// carrying the same items under reworded titles passes the guard and hands
// off the complete authorized group as a kept round whose payload is the
// exact stored scope byte for byte (#957 joint contract: the Connector
// accepts a kept payload only byte-exact or nil). The unchanged content
// must not invalidate the start entry the click re-claims; the display
// synonym never becomes a durable scope change.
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
	// Guard passed: the identical carry (renamed titles) is a kept authorized
	// handoff of the exact stored scope, never a replacement or a refusal.
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeKept || !resp.Scope.Authorized {
		t.Fatalf("a synonymous rename via local_id must hand off as a kept authorized scope: %+v", resp.Scope)
	}
	stored := carried957Scope(t)
	if resp.Scope.Scope == nil || !reflect.DeepEqual(*resp.Scope.Scope, *stored) {
		t.Fatalf("the kept handoff must carry the exact stored scope byte for byte: %+v", resp.Scope.Scope)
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

// A regenerated identity (new local_id) over a reworded title never matches
// through any title/ID proxy: on a text round the change reaches the
// existing independent verifier, and only its explicit confirmation hands
// the adjusted scope off as an authorized replacement. No Intake-side
// write happens either way.
func TestScopeRegeneratedIdentityVerifiedByTextRound(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Determine only whether\"*)\n")
	payload := issueTestRPC(t, 9, "cv_authorize_issue", `{}`)
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' '确认，就是这两项，开工。'\n    ;;\n  *)\n")
	for i, c := range []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(
			`{"local_id":"wb-regen","title":"工作台拆分升级","body":"## Goal\n- 工作台拆分"}`,
			`{"local_id":"ops-regen","title":"运维区升级","body":"## Goal\n- 运维区拆分","depends_on":["wb-regen"]}`)},
	} {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
			issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString("    printf '%s' '范围微调后重新提交。'\n    ;;\nesac\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-regen",
		dialog.Message{ID: "m-regen", Role: "user", Text: "这两项就是之前说的工作台和运维区，标题更新了，开工"})
	q.ProposalScope = carried957Scope(t)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("group writes stay on the Connector: creates=%+v", creates)
	}
	if resp.Scope == nil || !resp.Scope.Authorized || resp.Scope.Disposition != dialog.ScopeReplaced {
		t.Fatalf("a verifier-confirmed identity change must hand off as an authorized replacement: %+v", resp.Scope)
	}
	if resp.Scope.Scope == nil || len(resp.Scope.Scope.Items) != 2 ||
		resp.Scope.Scope.Items[0].LocalID != "wb-regen" {
		t.Fatalf("the replacement must be the exact submitted scope: %+v", resp.Scope.Scope)
	}
}

// A verified preview round stays usable end-to-end even when the model
// emits an empty final reply after cv_draft (#957): the deterministic
// minimal preview line carries the round, reusing the proposal scope as
// the only item list. A supplied model reply is kept verbatim. Arbitrary
// empty responses without a scope keep failing closed (unchanged).
func TestScopePreviewEmptyModelReplyFallsBackDeterministically(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-empty-reply",
		dialog.Message{ID: "m-empty", Role: "user", Text: "给我预览一下这两项"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Scope == nil || resp.ProposalScope == nil {
		t.Fatalf("preview with an empty reply must still produce the scope: %+v", resp)
	}
	if strings.TrimSpace(resp.Question) != scopePreviewReply {
		t.Fatalf("empty model reply must fall back to the deterministic preview line: %q", resp.Question)
	}
}

// A meaningful model closing reply on a preview round is kept verbatim.
func TestScopePreviewKeepsSuppliedModelReply(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "这是双方说定的范围预览。")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-kept-reply",
		dialog.Message{ID: "m-kept", Role: "user", Text: "给我预览一下这两项"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if strings.TrimSpace(resp.Question) != "这是双方说定的范围预览。" {
		t.Fatalf("a supplied model reply must be kept: %q", resp.Question)
	}
}
