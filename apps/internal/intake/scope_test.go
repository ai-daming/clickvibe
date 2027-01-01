package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Proposal-scope item JSON builders for the scripted-model tool I/O tests.
func scopeItemArgs(items ...string) string {
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

func scopeWorkbenchItem(dups, decision string) string {
	s := `{"local_id":"workbench","title":"拆分工作台改造","body":"## Goal\n- 工作台拆分"`
	if dups != "" {
		s += `,"duplicates":[` + dups + `]`
	}
	if decision != "" {
		s += `,"decision":"` + decision + `","reuse":"100"`
	}
	return s + "}"
}

func scopeOpsItem(dep string) string {
	s := `{"local_id":"ops","title":"拆分运维区改造","body":"## Goal\n- 运维区拆分"`
	if dep != "" {
		s += `,"depends_on":["` + dep + `"]`
	}
	return s + "}"
}

func capableRequest(scope string, msgs ...dialog.Message) dialog.Request {
	return dialog.Request{
		Scope: scope, Project: "demo", NextVersion: 1,
		Capabilities: []string{dialog.CapabilityProposalScope},
		Messages:     msgs,
	}
}

func startRequest(scope string) dialog.Request {
	q := capableRequest(scope)
	q.Start = true
	q.Messages = []dialog.Message{{ID: "m-start-" + scope, Role: "user", Text: "按上面确认的范围开工"}}
	return q
}

// recordedJSON reads one recorded raw MCP tool reply from a recorded script.
func recordedJSON(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A capable caller previewing a two-item agreed scope (workbench + ops with
// a real dependency) gets one confirmable ProposalScope with every item
// complete and a per-item idempotency key; nothing is written.
func TestScopeDraftPreviewCarriesWholeGroup(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, dir := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "已提交整组预览。")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-preview-group",
		dialog.Message{ID: "m-group", Role: "user", Text: "同意拆分，工作台和运维区一起，先给我预览"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("expected a two-item scope preview, got %+v", resp)
	}
	s := resp.ProposalScope
	if s.Version != 1 || s.IssueDigest == "" {
		t.Fatalf("preview must be materialized with version and digest: %+v", s)
	}
	if s.Items[0].LocalID != "workbench" || s.Items[1].LocalID != "ops" {
		t.Fatalf("items out of order or incomplete: %+v", s.Items)
	}
	for i, it := range s.Items {
		if it.Title == "" || it.Body == "" || it.RequestID == "" {
			t.Fatalf("item %d incomplete: %+v", i, it)
		}
	}
	if len(s.Items[1].DependsOn) != 1 || s.Items[1].DependsOn[0] != "workbench" {
		t.Fatalf("real dependency lost: %+v", s.Items[1])
	}
	if resp.Draft != nil || resp.Ready {
		t.Fatalf("preview must not be a legacy draft or Ready: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("preview must not write issues: %+v", creates)
	}
	_ = recordedJSON(t, dir, "2.json")
}

// cv_ready carrying the agreed scope: the Start entry keeps the agreed-scope
// context (version 0, not a confirmable preview) and creates nothing.
func TestScopeReadyCarriesAgreedScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	const reply = "范围已收敛，可以点「开始开发」。"
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_ready", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, reply)
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-ready-group",
		dialog.Message{ID: "m-ready", Role: "user", Text: "就这两项，收敛一下"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !resp.Ready || resp.Question != reply {
		t.Fatalf("ready round must keep the Start entry and reply: %+v", resp)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("ready must carry the agreed scope: %+v", resp)
	}
	if resp.ProposalScope.Version != 0 {
		t.Fatalf("ready scope is context only, not a confirmable preview: %+v", resp.ProposalScope)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("ready scope must not write issues: %+v", creates)
	}
}

// A legacy caller (no capability declared) must never receive a multi-item
// scope: the tool refuses the whole submission instead of letting the model
// hand over only the first item.
func TestLegacyCallerMultiItemScopeBlocked(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	const reply = "当前渠道不支持整组提案，我们先按单张流程确认工作台。"
	script, dir := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem(""))},
	}, reply)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-legacy-multi", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-legacy", Role: "user", Text: "预览一下两区的拆分"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.ProposalScope != nil || resp.Draft != nil {
		t.Fatalf("legacy caller must not receive a scope or a reduced draft: %+v", resp)
	}
	if !strings.Contains(recordedJSON(t, dir, "2.json"), "不支持整组提案") {
		t.Fatalf("the tool refusal is missing: %s", recordedJSON(t, dir, "2.json"))
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("blocked submission must not write: %+v", creates)
	}
}

// A single-item scope from a legacy caller is equivalent to the legacy
// single draft: the preview path is unchanged.
func TestLegacyCallerSingleItemScopeMapsToLegacyDraft(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""))},
	}, "")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-legacy-single", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-legacy-single", Role: "user", Text: "只预览工作台"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft == nil || resp.Draft.Title != "拆分工作台改造" || resp.Draft.RequestID == "" {
		t.Fatalf("single-item scope must materialize the legacy draft: %+v", resp)
	}
	if resp.ProposalScope != nil {
		t.Fatalf("legacy caller must not receive a scope: %+v", resp.ProposalScope)
	}
}

// An authorized start on a single-item scope follows the existing one-issue
// write path unchanged.
func TestScopeStartSingleItemWritesOneIssue(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""))},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	resp := issueTestPostOK(t, h, issueTestToken, startRequest("scope-start-single"))
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != "拆分工作台改造" {
		t.Fatalf("authorized single-item start must write exactly one issue: %+v resp=%+v", creates, resp)
	}
	if resp.Draft == nil || resp.Draft.RequestID != creates[0].RequestID {
		t.Fatalf("created candidate missing or mismatched: %+v", resp)
	}
}

// An authorized start on a multi-item scope from a capable trusted caller
// hands the complete exact scope to the Connector for execution (#957): no
// partial first-item write, no Intake-side per-item write, and a typed
// authorized handoff that is not a creation receipt.
func TestScopeStartGroupHandsOffCompleteScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	resp := issueTestPostOK(t, h, issueTestToken, startRequest("scope-start-group"))
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("group start must not write any issue on the Intake side: %+v", creates)
	}
	if resp.Draft != nil || resp.Reuse != "" {
		t.Fatalf("the handoff must not carry a legacy write result: %+v", resp)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 || resp.ProposalScope.Version != 1 {
		t.Fatalf("the authorized scope must be materialized: %+v", resp.ProposalScope)
	}
	if resp.Scope == nil || !resp.Scope.Authorized || resp.Scope.Scope == nil ||
		len(resp.Scope.Scope.Items) != 2 || resp.Scope.Scope.Version != 1 ||
		(resp.Scope.Disposition != dialog.ScopeKept && resp.Scope.Disposition != dialog.ScopeReplaced) {
		t.Fatalf("the round must hand off the complete authorized scope: %+v", resp.Scope)
	}
	if err := resp.Scope.Scope.Validate(); err != nil {
		t.Fatalf("the handed-off scope must stay structurally valid: %v", err)
	}
}

// Similar open issues concentrate into one per-item clarification while the
// already decided item and its content are preserved in the preview.
func TestScopeDuplicateClarificationPreservesDecidedItems(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "工作台小改", "已有的工作台改动"))
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(
			scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, ""),
			scopeOpsItem("workbench"))},
	}, "")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-clarify-dups",
		dialog.Message{ID: "m-dups", Role: "user", Text: "两区都要，先预览"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !strings.Contains(resp.Question, "#100") {
		t.Fatalf("clarification must ask about the undecided item: %+v", resp)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("undecided duplicates must not shrink the scope: %+v", resp)
	}
	if got := resp.ProposalScope.Items[0].Duplicates; len(got) != 1 || got[0].ID != "100" || got[0].Title != "工作台小改" {
		t.Fatalf("candidate must be validated against the snapshot: %+v", got)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("clarification round must not write: %+v", creates)
	}
}

// An explicit per-item reuse decision is honored without a write: the whole
// item resolves to the legacy reuse result.
func TestScopeSingleItemExplicitReuseReusesIssue(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "工作台小改", "已有的工作台改动"))
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, "reuse"))},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	resp := issueTestPostOK(t, h, issueTestToken, startRequest("scope-start-reuse"))
	if resp.Reuse != "100" {
		t.Fatalf("explicit reuse must resolve to the legacy reuse result: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("reuse must not create an issue: %+v", creates)
	}
}

// A dependency that guesses an issue number is structurally rejected at the
// tool boundary: dependencies are local references only.
func TestScopeGuessedDependencyNumberRejected(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	script, dir := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("#5"))},
	}, "依赖引用不对，我重新整理。")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-bad-dep",
		dialog.Message{ID: "m-dep", Role: "user", Text: "运维区依赖工作台，预览一下"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.ProposalScope != nil || resp.Draft != nil {
		t.Fatalf("a guessed dependency must not materialize anything: %+v", resp)
	}
	if !strings.Contains(recordedJSON(t, dir, "2.json"), "不得猜测工单编号") {
		t.Fatalf("the tool must reject the guessed number: %s", recordedJSON(t, dir, "2.json"))
	}
}

// A moved open-issue set invalidates the round's prepared snapshot: nothing
// is created or reused, and the refusal explains what is blocked.
func TestScopeStaleSnapshotBlockedWithoutShrinking(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	// First list call (cv_prepare_issue) sees an empty set; the scope check
	// then sees a changed set.
	backend.queueItems("demo", nil, []protocol.Item{issueTestItem("101", "新工单", "别人刚建的工单")})
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""))},
	}, "")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-stale-snap",
		dialog.Message{ID: "m-stale", Role: "user", Text: "预览工作台"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "changed" {
		t.Fatalf("stale snapshot must surface as a changed conflict: %+v", resp)
	}
	if !strings.Contains(resp.Question, "没有创建任何工单") || !strings.Contains(resp.Question, "查重结论") {
		t.Fatalf("changed refusal must state that nothing was written and what needs recheck: %+v", resp)
	}
	// The submitted scope and its complete content survive as recoverable
	// discussion context (version 0, never confirmable from a stale basis).
	if resp.ProposalScope == nil || resp.ProposalScope.Version != 0 || len(resp.ProposalScope.Items) != 1 || resp.ProposalScope.Items[0].Body == "" {
		t.Fatalf("stale comparison must still preserve the recoverable scope: %+v", resp.ProposalScope)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("stale snapshot round must not write: %+v", creates)
	}
}

// A capable caller confirming a multi-item preview is refused without
// writes: confirmation is not a group execution, and nothing shrinks.
// A capable caller confirming a displayed multi-item scope hands the exact
// confirmed scope to the trusted Connector for execution (#957): nothing is
// written on the Intake side and no creation receipt is produced.
func TestConfirmGroupScopeHandsOffCompleteScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	items := []protocol.Item{issueTestItem("100", "已有工单", "已有")}
	backend.setItems("demo", items...)
	scope := dialog.ProposalScope{
		Version: 1, IssueDigest: issueDigest(items),
		Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))},
	}
	for i := range scope.Items {
		scope.Items[i].RequestID = fmt.Sprintf("req-%d", i)
	}
	script := issueTestToolScript(t, nil, "不会被调用")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-confirm-group")
	q.Confirm = true
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("group confirm must not write: %+v", creates)
	}
	if resp.Draft != nil || resp.Reuse != "" {
		t.Fatalf("the handoff must not carry a legacy write result: %+v", resp)
	}
	if resp.Scope == nil || !resp.Scope.Authorized || resp.Scope.Disposition != dialog.ScopeKept ||
		resp.Scope.Scope == nil || len(resp.Scope.Scope.Items) != 2 || resp.Scope.Scope.Version != 1 {
		t.Fatalf("the confirmed scope must be authorized as the exact displayed group: %+v", resp.Scope)
	}
}

// A capable caller confirming a single-item scope reuses the legacy
// one-issue write path unchanged, bound to the displayed version, snapshot
// digest and per-item request key.
func TestConfirmSingleItemScopeWritesLegacyPath(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	item := jsonItem(t, scopeWorkbenchItem("", ""))
	item.RequestID = "req-displayed"
	scope := dialog.ProposalScope{Version: 1, IssueDigest: issueDigest(nil), Items: []dialog.Proposal{item}}
	script := issueTestToolScript(t, nil, "不会被调用")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-confirm-single")
	q.Confirm = true
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != "拆分工作台改造" {
		t.Fatalf("single-item confirm must write one issue: %+v resp=%+v", creates, resp)
	}
	if creates[0].RequestID != "req-displayed" {
		t.Fatalf("confirm must reuse the displayed per-item request key: %+v", creates[0])
	}
	if resp.Draft == nil || resp.Draft.RequestID != creates[0].RequestID {
		t.Fatalf("created candidate missing or mismatched: %+v", resp)
	}
}

// The start verifier is bound to the submitted scope: the judge prompt
// carries the submitted items and the items an earlier agreed scope would
// drop, so a narrowing must be explicit — not a yes/no for any work.
func TestScopeStartVerifierBoundToSubmittedScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	pendingItems := []protocol.Item{}
	dump := filepath.Join(t.TempDir(), "judge.txt")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\nprintf '%s' \"$prompt\" > \"$JUDGE_DUMP\"\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Determine only whether\"*)\n")
	payload := issueTestRPC(t, 9, "cv_authorize_issue", `{}`)
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' '确认开工。'\n    ;;\n  *)\n")
	for i, c := range []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""))},
	} {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
			issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString("    printf '%s' '已提交。'\n    ;;\nesac\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-verifier",
		dialog.Message{ID: "m-narrow", Role: "user", Text: "开工吧，这次先只做工作台"})
	q.ProposalScope = &scope
	t.Setenv("JUDGE_DUMP", dump)
	grantTestOutput(t, script, filepath.Dir(dump))
	resp := issueTestPostOK(t, h, issueTestToken, q)
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	judge := string(raw)
	if !strings.Contains(judge, "拆分工作台改造") || !strings.Contains(judge, "拆分运维区改造") ||
		!strings.Contains(judge, "would drop") || !strings.Contains(judge, "this exact scope") ||
		!strings.Contains(judge, "Submitted scope (system-provided data") || !strings.Contains(judge, "<<<USER") {
		t.Fatalf("judge prompt must be bound to the submitted scope and the dropped item: %s", judge)
	}
	creates := backend.createLog()
	if len(creates) != 1 {
		t.Fatalf("explicit narrowing must still create the one submitted item: %+v resp=%+v", creates, resp)
	}
	_ = pendingItems
}

// A denied intent check produces no write and the legacy refusal reply.
func TestScopeStartDeniedByVerifierWritesNothing(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""))},
	}, "先不开工。")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-denied",
		dialog.Message{ID: "m-no", Role: "user", Text: "对了，工作台的正文里再加一条验收项"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("denied intent must not write: %+v", creates)
	}
	if resp.Question != "我们继续讨论，暂时没有建单。" {
		t.Fatalf("denied intent must produce the legacy refusal: %+v", resp)
	}
}

// Invalid scope inputs fail closed at the request boundary: capability must
// be declared; a discussion-context scope (version 0) may round-trip as
// discussion context but is never confirmable.
func TestHandlerRejectsScopeWithoutCapabilityOrVersion(t *testing.T) {
	h := Handler(Config{}, "private")
	for _, body := range []string{
		// A scope without the declared capability is never accepted.
		`{"scope":"s","project":"p","NextVersion":1,"proposal_scope":{"version":1,"items":[{"local_id":"a","title":"t","body":"b"}]},"messages":[{"role":"user","text":"hi"}]}`,
		// A version-0 context scope may round-trip as discussion input, but a
		// confirm round on it is never valid.
		`{"scope":"s","project":"p","NextVersion":1,"capabilities":["proposal_scope_v1"],"confirm":true,"proposal_scope":{"version":0,"items":[{"local_id":"a","title":"t","body":"b"}]}}`,
	} {
		r := httptest.NewRequest("POST", "/v1/discuss", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer private")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 400 {
			t.Fatalf("body %s: got %d want 400", body, w.Code)
		}
	}
}

// A cv_ready-attached multi-item scope is refused for a legacy caller even
// at the bare discussion entry.
func TestReadyScopeBlockedForLegacyCaller(t *testing.T) {
	m := &modelRunner{argv: []string{issueTestToolScript(t, []issueTestTool{
		{name: "cv_ready", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem(""))},
	}, "先讨论拆分方式。")}, timeout: 10 * time.Second}
	out, err := m.discuss(context.Background(), "prompt", "两区怎么拆？", nil, nil, &chatActions{}, nil, nil)
	if err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if out.Ready || out.Scope != nil {
		t.Fatalf("legacy caller must not receive a ready scope: %+v", out)
	}
}

// jsonItem decodes an item JSON literal into a Proposal for request-shaped
// tests.
func jsonItem(t *testing.T, raw string) dialog.Proposal {
	t.Helper()
	var p dialog.Proposal
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// A follow-up round carrying the versioned scope keeps the whole group in
// the model's prompt context; a partial decision (one item reusing, one
// undecided) is resubmitted whole with the decided item preserved.
func TestScopeFollowUpCarriesPendingScopeWithoutShrinking(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "工作台小改", "已有的工作台改动"))
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\nprintf '%s' \"$prompt\" > \"$PROMPT_DUMP\"\n")
	calls := []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(
			scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, "reuse"),
			scopeOpsItem("workbench"))},
	}
	for i, c := range calls {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
			issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString("printf '%s' '已按沿用决定更新范围。'\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem("workbench"))}}
	q := capableRequest("scope-followup",
		dialog.Message{ID: "m-followup", Role: "user", Text: "工作台那张沿用 #100"})
	q.ProposalScope = &scope
	t.Setenv("PROMPT_DUMP", dump)
	grantTestOutput(t, script, filepath.Dir(dump))
	resp := issueTestPostOK(t, h, issueTestToken, q)
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Pending Scope (v1, background context): 2 items") ||
		!strings.Contains(string(raw), "运维区") {
		t.Fatalf("follow-up prompt must carry the whole pending scope: %s", raw)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("resubmission must keep both items: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("draft follow-up must not write: %+v", creates)
	}
}

// The discovery path must advertise a schema that accepts an items-only
// submission (no unconditional top-level title/body requirement), and the
// same items-only contract must succeed through the real tool endpoint.
func TestToolsListAdvertisesItemsOnlySchema(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "tools.txt")
	var b strings.Builder
	b.WriteString("curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\",\"params\":{}}' \"$CLICKVIBE_MCP\" > \"$TOOLS_DUMP\" || exit 30\n")
	for i, c := range []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	} {
		p := issueTestRPC(t, i+2, c.name, c.args)
		b.WriteString("curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
			issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString("printf '%s' '已提交整组预览。'\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-schema-discovery",
		dialog.Message{ID: "m-schema", Role: "user", Text: "两区都要，先给我预览"})
	t.Setenv("TOOLS_DUMP", dump)
	resp := issueTestPostOK(t, h, issueTestToken, q)
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	tools := string(raw)
	if !strings.Contains(tools, `"cv_draft"`) {
		t.Fatalf("discovery must advertise cv_draft: %s", tools)
	}
	if strings.Contains(tools, `"required":["title","body"],"additionalProperties":false}`) {
		t.Fatalf("schema must not require top-level title/body unconditionally: %s", tools)
	}
	if !strings.Contains(tools, `"anyOf":[{"required":["title","body"]},{"required":["items"]}]`) {
		t.Fatalf("schema must allow an items-only submission: %s", tools)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("items-only submission through the endpoint must succeed: %+v", resp)
	}
}

// cv_use_draft is refused while a pending agreed scope exists — the legacy
// single-draft shortcut must not write one item out of a group.
func TestUseDraftRefusedWhileScopePending(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, dir := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_use_draft", args: `{}`},
	}, "被拒绝了。")
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-usedraft",
		dialog.Message{ID: "m-usedraft", Role: "user", Text: "就把现在这份草稿建了吧"})
	q.Pending = &dialog.Draft{Version: 1, RequestID: "pending-req", Title: "旧草稿", Body: "旧正文"}
	q.ProposalScope = &scope
	issueTestPostOK(t, h, issueTestToken, q)
	if es, _ := os.ReadDir(dir); true {
		for _, e := range es {
			raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			t.Logf("DBG %s: %s", e.Name(), raw)
		}
	}
	if !strings.Contains(recordedJSON(t, dir, "1.json"), "整组范围") {
		t.Fatalf("cv_use_draft must be refused while a group scope is pending: %s", recordedJSON(t, dir, "1.json"))
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("refused use_draft must not write: %+v", creates)
	}
}

// An authenticated Start click grants the carried scope only: the clicked
// group can never become a single-item create without an explicit narrowing
// in the user's own words.
func TestClickedGroupSingleItemRefused(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""))},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := startRequest("scope-click-narrow")
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a click cannot narrow a carried group into a single write: %+v", creates)
	}
	if !strings.Contains(resp.Question, "没有创建任何工单") || !strings.Contains(resp.Question, "完整范围已原样保留") {
		t.Fatalf("refusal must state no write and preserved scope: %+v", resp)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("the carried group must survive the refusal: %+v", resp.ProposalScope)
	}
}

// A natural-language legacy title/body submission that would drop items from
// a pending agreed scope is blocked before any write; the independent
// verifier judges only whether the user's own words narrow explicitly.
func TestLegacyTitleWriteBlockedWhileScopePending(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	calls := []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}
	var b strings.Builder
	b.WriteString(`prompt=$(cat)
case "$prompt" in
  *"Determine only whether"*)
    case "$prompt" in
      *"would drop"*) printf '%s' '没有明确要求只做这一项。' ;;
      *) curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '
` + issueTestRPC(t, 9, "cv_authorize_issue", `{}`) + `' "$CLICKVIBE_MCP" >/dev/null || exit 23
    esac ;;
  *)
`)
	for i, c := range calls {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " + issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString("    printf '%s' '已提交。'\nesac\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-legacy-title",
		dialog.Message{ID: "m-title", Role: "user", Text: "开工吧，就建修复登录超时那张"})
	q.ProposalScope = &scope
	t.Setenv("JUDGE_DUMP", filepath.Join(t.TempDir(), "unused.txt"))
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a legacy write must not silently shrink the pending scope: %+v", creates)
	}
	if resp.Question != "我们继续讨论，暂时没有建单。" {
		t.Fatalf("the denied legacy create must keep the truthful no-write reply: %+v", resp)
	}
}

// With an explicit narrowing confirmed by the independent verifier, the
// legacy single write proceeds — the user narrowed, not the model.
func TestLegacyTitleNarrowedByVerifierWrites(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	var b strings.Builder
	b.WriteString(`prompt=$(cat)
case "$prompt" in
  *"Determine only whether"*)
    case "$prompt" in
      *"would drop"*) curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '
` + issueTestRPC(t, 9, "cv_authorize_issue", `{}`) + `' "$CLICKVIBE_MCP" >/dev/null || exit 23 ;;
      *) printf '%s' '没有明确要求。'
    esac ;;
  *)
`)
	for i, c := range []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	} {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " + issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString(`    printf '%s' '已提交。'
esac
`)
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-legacy-narrow",
		dialog.Message{ID: "m-narrow2", Role: "user", Text: "这次明确只建修复登录超时，运维区先不做"})
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != "修复登录超时" {
		t.Fatalf("an explicitly narrowed legacy write must proceed: %+v resp=%+v", creates, resp)
	}
}

// Confirm without the displayed snapshot digest or a stable per-item request
// key is refused — no fallback fabricates either.
func TestConfirmScopeRequiresDisplayedDigestAndKeys(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, nil, "不会被调用")

	item := jsonItem(t, scopeWorkbenchItem("", ""))
	for _, tc := range []struct {
		name   string
		mutate func(*dialog.ProposalScope)
	}{{name: "no digest", mutate: func(s *dialog.ProposalScope) {
		s.Version, s.IssueDigest = 1, ""
	}}, {name: "no request key", mutate: func(s *dialog.ProposalScope) {
		s.Version, s.IssueDigest = 1, issueDigest(nil)
		item.RequestID = ""
		s.Items = []dialog.Proposal{item}
	}}} {
		t.Run(tc.name, func(t *testing.T) {
			scope := dialog.ProposalScope{Items: []dialog.Proposal{item}}
			tc.mutate(&scope)
			q := capableRequest("scope-confirm-" + tc.name)
			q.Confirm = true
			q.ProposalScope = &scope
			_, err := issueTestRunTurn(t, srv, script, q)
			var pe *dialog.PhaseError
			if !errors.As(err, &pe) || pe.Status != 422 {
				t.Fatalf("confirm without displayed %s must be refused with 422, got %v", tc.name, err)
			}
		})
	}
}

// A failed open-issue lookup after a scope submission preserves the whole
// scope and its content as recoverable context and states what needs
// rechecking; nothing is written.
func TestScopeItemsLookupFailurePreservesScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setFailListFrom("demo", 2) // prepare succeeds, the check lookup fails
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "")
	h := issueTestHandler(t, srv, script)
	q := capableRequest("scope-items-fail",
		dialog.Message{ID: "m-fail", Role: "user", Text: "两区都要，先预览"})
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a failed lookup must not write: %+v", creates)
	}
	if !strings.Contains(resp.Question, "没有创建任何工单") || !strings.Contains(resp.Question, "无法核对逐项查重结论") {
		t.Fatalf("the failed lookup must state what needs recheck: %+v", resp)
	}
	if resp.ProposalScope == nil || resp.ProposalScope.Version != 0 || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("the whole scope must survive as recoverable context: %+v", resp.ProposalScope)
	}
}

// A version-0 ready-context scope round-trips into a discussion round as
// background context (never confirmable), and the carried group still bars a
// single-item write.
func TestReadyContextScopeRoundTrips(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\nprintf '%s' \"$prompt\" >> \"$PROMPT_DUMP\"\n")
	b.WriteString("printf '%s' '已收到，我们继续讨论。'\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 0, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-v0-roundtrip",
		dialog.Message{ID: "m-v0", Role: "user", Text: "补充一下：运维区的验收要覆盖告警"})
	q.ProposalScope = &scope
	t.Setenv("PROMPT_DUMP", dump)
	grantTestOutput(t, script, filepath.Dir(dump))
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Conflict != "" || resp.Draft != nil {
		t.Fatalf("a v0 context scope must round-trip as plain discussion: %+v", resp)
	}
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "Pending Scope (v0, background context): 2 items") {
		t.Fatalf("the v0 context scope must render as background context: %s", raw)
	}
}

// A follow-up correction resubmits the whole scope: the corrected item
// carries the corrected body, unchanged items keep their complete verified
// content and duplicate decisions, and the context carries full bodies.
func TestScopeFollowUpCorrectionPreservesDecisionsAndBodies(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "工作台小改", "已有的工作台改动"))
	dump := filepath.Join(t.TempDir(), "prompt.txt")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\nprintf '%s' \"$prompt\" > \"$PROMPT_DUMP\"\n")
	calls := []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(
			scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, "reuse"),
			scopeOpsItem("workbench"))},
	}
	for i, c := range calls {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " + issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString("printf '%s' '已按更正更新范围。'\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	// Prior scope: workbench decided reuse #100 with verified content.
	workbench := jsonItem(t, scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, "reuse"))
	workbench.Decision, workbench.Reuse = dialog.ProposalDecisionReuse, "100"
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{workbench, jsonItem(t, scopeOpsItem("workbench"))}}
	q := capableRequest("scope-correction",
		dialog.Message{ID: "m-corr", Role: "user", Text: "运维区的正文改成：运维区拆分，含告警验收"})
	q.ProposalScope = &scope
	t.Setenv("PROMPT_DUMP", dump)
	grantTestOutput(t, script, filepath.Dir(dump))
	resp := issueTestPostOK(t, h, issueTestToken, q)
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	// The context carries complete prior content, not clipped titles.
	if !strings.Contains(prompt, "## Goal") || !strings.Contains(prompt, "complete confirmed content") {
		t.Fatalf("follow-up context must carry complete prior bodies: %s", prompt)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("the correction must resubmit the whole scope: %+v", resp)
	}
	got := resp.ProposalScope.Items
	if got[0].Decision != dialog.ProposalDecisionReuse || got[0].Reuse != "100" {
		t.Fatalf("the unchanged item must keep its verified duplicate decision: %+v", got[0])
	}
	if got[0].Body != "## Goal\n- 工作台拆分" {
		t.Fatalf("the unchanged item must keep its complete verified content: %+v", got[0])
	}
}

// A model-recorded "new" decision never replaces the caller's ack: a
// single-item start over a similar open issue still needs the duplicates
// round-trip, exactly like the legacy path.
func TestScopeSingleItemNewWithDuplicatesNeedsAck(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "工作台小改", "已有的工作台改动"))
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: `{"items":[{"local_id":"workbench","title":"拆分工作台改造","body":"## Goal\\n- 工作台拆分","duplicates":[{"id":"100","title":"工作台小改"}],"decision":"new"}]}`},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	resp := issueTestPostOK(t, h, issueTestToken, startRequest("scope-start-new-dup"))
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a model-recorded new decision must not bypass the duplicates ack: %+v", creates)
	}
	if resp.Conflict != "duplicates" {
		t.Fatalf("the duplicates round-trip must be required: %+v", resp)
	}
}

// The discussion prompt stays consistent with the corrected issue contract:
// no blanket "file the prerequisite first" guidance, and no instruction to
// use guessed issue numbers for in-scope placeholders.
func TestScopePromptMatchesCorrectedDoc(t *testing.T) {
	s := modelInstructions
	if strings.Contains(s, "file the prerequisite issue first") || strings.Contains(s, "Depends-on: #N") {
		t.Fatalf("prompt must not carry blanket prerequisite-first or guessed-number guidance: %s", s)
	}
	if !strings.Contains(s, "independent items are never chained") || !strings.Contains(s, "scope-local identity") {
		t.Fatalf("prompt must express real dependencies between in-scope items only: %s", s)
	}
}

// F1: after a legacy entry refuses a multi-item scope, the refusal records a
// blocked state: a later "legal" single-item submission in the same turn is
// refused too — no reduced piece of the refused group may be captured.
func TestRejectedLegacyGroupBlocksLaterSingleItem(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, dir := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem(""))},
		{name: "cv_draft", args: issueTestDraftJSON},
	}, "那先提交工作台这张。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-legacy-blocked", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-legacy-block", Role: "user", Text: "预览两区拆分，不行就先来工作台"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil || resp.ProposalScope != nil {
		t.Fatalf("no reduced piece of the refused group may be captured: %+v", resp)
	}
	if !strings.Contains(recordedJSON(t, dir, "2.json"), "不支持整组提案") {
		t.Fatalf("the group refusal is missing: %s", recordedJSON(t, dir, "2.json"))
	}
	if !strings.Contains(recordedJSON(t, dir, "3.json"), "不能改为只提交") {
		t.Fatalf("the later single-item call must be refused too: %s", recordedJSON(t, dir, "3.json"))
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("blocked turn must not write: %+v", creates)
	}
}

// F1: matching between a submitted item set and the prior agreed scope is
// bijective — one submitted item can never stand in for two prior items,
// whatever their titles or local IDs are. A click grants the carried scope
// only, so the scope check itself is exercised without the verifier.
func TestScopeProceedsMatchingIsBijective(t *testing.T) {
	m := &modelRunner{}
	prior := func(items ...dialog.Proposal) *dialog.ProposalScope {
		return &dialog.ProposalScope{Version: 1, Items: items}
	}
	a := dialog.Proposal{LocalID: "wb", Title: "同一标题", Body: "A"}
	b := dialog.Proposal{LocalID: "ops", Title: "同一标题", Body: "B"}
	one := dialog.Proposal{LocalID: "wb", Title: "同一标题", Body: "A"}
	// Two prior items, one submitted item sharing their title: dropped.
	if ok, err := m.scopeProceeds(t.Context(), "开工", &dialog.ProposalScope{Items: []dialog.Proposal{one}}, prior(a, b), true); ok || err != nil {
		t.Fatalf("one submitted item must not cover two prior items: ok=%v err=%v", ok, err)
	}
	// Two prior items, both resubmitted with changed titles but same local
	// IDs: covered.
	renamed := []dialog.Proposal{
		{LocalID: "wb", Title: "改后的工作台", Body: "A"},
		{LocalID: "ops", Title: "改后的运维区", Body: "B"},
	}
	if ok, err := m.scopeProceeds(t.Context(), "开工", &dialog.ProposalScope{Items: renamed}, prior(a, b), true); !ok || err != nil {
		t.Fatalf("a whole resubmission with changed titles must proceed: ok=%v err=%v", ok, err)
	}
	// One prior item, one submitted item sharing the title: covered.
	if ok, err := m.scopeProceeds(t.Context(), "开工", &dialog.ProposalScope{Items: []dialog.Proposal{one}}, prior(a), true); !ok || err != nil {
		t.Fatalf("an equal single resubmission must proceed: ok=%v err=%v", ok, err)
	}
	// One prior item, one submitted item with a new local ID but the same
	// title: covered by title.
	retitled := dialog.Proposal{LocalID: "new-id", Title: "同一标题", Body: "A"}
	if ok, err := m.scopeProceeds(t.Context(), "开工", &dialog.ProposalScope{Items: []dialog.Proposal{retitled}}, prior(a), true); !ok || err != nil {
		t.Fatalf("title identity still covers a renamed local ID: ok=%v err=%v", ok, err)
	}
	// Two prior items, one submitted per title via local IDs, one missing:
	// dropped.
	missing := []dialog.Proposal{{LocalID: "wb", Title: "另一标题", Body: "A"}}
	if ok, err := m.scopeProceeds(t.Context(), "开工", &dialog.ProposalScope{Items: missing}, prior(a, b), true); ok || err != nil {
		t.Fatalf("dropping one prior item must not proceed: ok=%v err=%v", ok, err)
	}
}

// F1: on a clicked group, even a preview-only legacy single draft is refused
// before it becomes actionable: no independently confirmable single draft
// may escape the pending scope, and the response carries no leftover draft.
func TestClickedGroupPreviewOnlyRefused(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: issueTestDraftJSON},
	}, "这是工作台的预览。")
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := startRequest("scope-click-preview")
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a preview must not write: %+v", creates)
	}
	if resp.Draft != nil {
		t.Fatalf("a clicked group must not expose a single confirmable draft: %+v", resp.Draft)
	}
	if !strings.Contains(resp.Question, "没有创建任何工单") || !strings.Contains(resp.Question, "完整范围已原样保留") {
		t.Fatalf("refusal must state no write and preserved scope: %+v", resp)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("the carried group must survive the refusal: %+v", resp.ProposalScope)
	}
}

// F1: a legacy title/body draft with unresolved duplicates is likewise
// refused while a group scope is pending: the constraint applies before the
// draft becomes confirmable, not only on the immediate create path.
func TestLegacyTitleDraftWithDuplicatesRefusedWhileScopePending(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "修复登录超时", "已有的登录超时修复"))
	dupJSON := `{"title":"修复登录超时","body":"## Goal\n- 修复登录超时","duplicates":["100"]}`
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: dupJSON},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := startRequest("scope-legacy-dupdraft")
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a click cannot narrow a carried group: %+v", creates)
	}
	if resp.Draft != nil {
		t.Fatalf("a duplicate-carrying single draft must not escape the pending scope: %+v", resp.Draft)
	}
	if !strings.Contains(resp.Question, "完整范围已原样保留") {
		t.Fatalf("refusal must state the preserved scope: %+v", resp)
	}
}

// With an explicit narrowing confirmed by the independent verifier, a
// preview-only legacy single draft proceeds unchanged — the same scope
// decision governs exposure, not just writes.
func TestLegacyPreviewNarrowedByVerifierPreviews(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	var b strings.Builder
	b.WriteString(`prompt=$(cat)
case "$prompt" in
  *"Determine only whether"*)
    case "$prompt" in
      *"would drop"*) curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '
` + issueTestRPC(t, 9, "cv_authorize_issue", `{}`) + `' "$CLICKVIBE_MCP" >/dev/null || exit 23 ;;
      *) printf '%s' '没有明确要求。'
    esac ;;
  *)
`)
	for i, c := range []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: issueTestDraftJSON},
	} {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " + issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString(`    printf '%s' '这是工作台的预览。'
esac
`)
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-preview-narrow",
		dialog.Message{ID: "m-preview-narrow", Role: "user", Text: "这次明确只看修复登录超时的预览，运维区先不做"})
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a narrowed preview must not write: %+v", creates)
	}
	if resp.Draft == nil || resp.Draft.Title != "修复登录超时" || resp.Draft.RequestID == "" {
		t.Fatalf("an explicitly narrowed preview must proceed: %+v", resp)
	}
	if resp.ProposalScope != nil {
		t.Fatalf("a legacy preview must not be wrapped as a scope: %+v", resp.ProposalScope)
	}
}

// F1: a cv_ready group refusal at an incapable entry is terminal: the
// "valid" single-item submission the model attempts afterwards is refused,
// the round output is the truthful group refusal, and nothing is written.
func TestReadyGroupRefusalBlocksLaterSingleItem(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, dir := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_ready", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem(""))},
		{name: "cv_draft", args: issueTestDraftJSON},
	}, "那就先提交工作台。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-ready-block", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-ready-block", Role: "user", Text: "收敛一下，不行就先预览工作台"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !strings.Contains(recordedJSON(t, dir, "1.json"), "不支持整组提案") {
		t.Fatalf("the cv_ready group refusal is missing: %s", recordedJSON(t, dir, "1.json"))
	}
	if !strings.Contains(recordedJSON(t, dir, "2.json"), "不能改为只提交") {
		t.Fatalf("the later single-item call must be refused too: %s", recordedJSON(t, dir, "2.json"))
	}
	if resp.Draft != nil || resp.ProposalScope != nil || resp.Ready {
		t.Fatalf("the refused group must be terminal for the round output: %+v", resp)
	}
	if !strings.Contains(resp.Question, "不支持整组提案") || !strings.Contains(resp.Question, "没有创建任何工单") {
		t.Fatalf("the round must end with the truthful group refusal: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("blocked turn must not write: %+v", creates)
	}
}

// F1: a single submission accepted earlier in the turn does not survive a
// later incapable-entry group refusal: the refusal is terminal across the
// round output, so the accepted single can never be written either.
func TestAcceptedSingleDoesNotSurviveGroupRefusal(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, dir := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: issueTestDraftJSON},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem(""))},
	}, "工作台已收到，运维区也一起提一下。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-single-then-group", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-single-group", Role: "user", Text: "先预览工作台，然后把两区一起建了"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !strings.Contains(recordedJSON(t, dir, "3.json"), "不支持整组提案") {
		t.Fatalf("the group refusal is missing: %s", recordedJSON(t, dir, "3.json"))
	}
	if resp.Draft != nil || resp.ProposalScope != nil {
		t.Fatalf("the earlier accepted single must not survive the refusal: %+v", resp)
	}
	if !strings.Contains(resp.Question, "不支持整组提案") {
		t.Fatalf("the round must end with the truthful group refusal: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("blocked turn must not write: %+v", creates)
	}
}

// F1: after an incapable-entry group refusal, a cv_use_draft confirm request
// on the legacy pending draft is never executed: the refusal is terminal.
func TestGroupRefusalBlocksUseDraftRequest(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, dir := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem(""))},
		{name: "cv_use_draft", args: `{}`},
	}, "那就把旧草稿建了吧。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-group-usedraft", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-group-usedraft", Role: "user", Text: "两区一起建，不行就按旧草稿建"}},
	}
	q.Pending = &dialog.Draft{Version: 1, RequestID: "pending-req", Title: "旧草稿", Body: "旧正文"}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !strings.Contains(recordedJSON(t, dir, "1.json"), "不支持整组提案") {
		t.Fatalf("the group refusal is missing: %s", recordedJSON(t, dir, "1.json"))
	}
	if resp.Draft != nil || resp.Reuse != "" {
		t.Fatalf("the pending draft request must not survive the refusal: %+v", resp)
	}
	if !strings.Contains(resp.Question, "不支持整组提案") {
		t.Fatalf("the round must end with the truthful group refusal: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("blocked turn must not write: %+v", creates)
	}
}

// F2: with a capable channel and a carried group, a cv_draft single item can
// no longer materialize as a versioned standalone preview: the whole-scope
// guard runs at the pre-exposure boundary, the refusal preserves the prior
// group as version-0 context, and nothing confirmable escapes.
func TestCarriedGroupSingleItemDraftRefusedBeforePreview(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_draft", args: scopeItemArgs(scopeWorkbenchItem("", ""))},
	}, "这是工作台那一项的预览。")
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := startRequest("scope-capable-draft-single")
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil {
		t.Fatalf("no single item may escape as a confirmable draft: %+v", resp.Draft)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 || resp.ProposalScope.Version != 0 {
		t.Fatalf("the carried group must survive as version-0 context, got %+v", resp.ProposalScope)
	}
	if !strings.Contains(resp.Question, "完整范围已原样保留") {
		t.Fatalf("refusal must state the preserved scope: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("refusal must not write: %+v", creates)
	}
}

// F2: a capable cv_create_issue single item with an undecided duplicate can
// no longer reach the clarification preview while a group is carried: the
// guard runs before the duplicate clarification is materialized.
func TestCarriedGroupUndecidedDuplicateRefusedBeforeClarification(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("100", "工作台小改", "已有的工作台改动"))
	item := scopeWorkbenchItem(`{"id":"100","title":"工作台小改"}`, "")
	script, _ := issueTestRecordedToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(item)},
	}, "请逐项决定重复处理。")
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := startRequest("scope-capable-dup-single")
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Draft != nil {
		t.Fatalf("the duplicate clarification must not materialize a confirmable draft: %+v", resp.Draft)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 || resp.ProposalScope.Version != 0 {
		t.Fatalf("the carried group must survive as version-0 context, got %+v", resp.ProposalScope)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("refusal must not write: %+v", creates)
	}
}

// F2: a capable cv_ready single item cannot replace a carried group with
// single-item context: after the verifier denies the narrowing, the refusal
// preserves the prior group and no Start entry is shown on top of it.
func TestCarriedGroupReadySingleItemPreservesGroup(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	var b strings.Builder
	b.WriteString(`prompt=$(cat)
case "$prompt" in
  *"Determine only whether"*) printf '%s' '没有明确要求。' ;;
  *)
`)
	for i, c := range []issueTestTool{
		{name: "cv_ready", args: scopeItemArgs(scopeWorkbenchItem("", ""))},
	} {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " + issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString(`    printf '%s' '就先收敛工作台吧。'
esac
`)
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-capable-ready-single",
		dialog.Message{ID: "m-ready-single", Role: "user", Text: "先只收敛工作台这一项"})
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Ready {
		t.Fatalf("a denied narrowing must not keep a Start entry: %+v", resp)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 || resp.ProposalScope.Version != 0 {
		t.Fatalf("the carried group must survive as version-0 context, got %+v", resp.ProposalScope)
	}
	if !strings.Contains(resp.Question, "完整范围已原样保留") {
		t.Fatalf("refusal must state the preserved scope: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("refusal must not write: %+v", creates)
	}
}

// F3: the one scope comparison is order-independent bijective matching: a
// full carry succeeds irrespective of item order, colliding titles can
// never let one item cover two, and a click cannot authorize an expanded
// item set.
func TestScopeDeltaOrderIndependentBijective(t *testing.T) {
	wb := dialog.Proposal{LocalID: "wb", Title: "工作台", Body: "A"}
	ops := dialog.Proposal{LocalID: "ops", Title: "运维区", Body: "B"}
	prior := &dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{wb, ops}}
	// Full carry in swapped order: covered.
	swapped := &dialog.ProposalScope{Items: []dialog.Proposal{ops, wb}}
	if ok, err := (&modelRunner{}).scopeProceeds(t.Context(), "开工", swapped, prior, true); !ok || err != nil {
		t.Fatalf("a whole resubmission must succeed irrespective of order: ok=%v err=%v", ok, err)
	}
	// Colliding titles: two prior items sharing a title, one submitted item
	// with that title: dropped.
	twin := dialog.Proposal{LocalID: "ops2", Title: "工作台", Body: "C"}
	one := &dialog.ProposalScope{Items: []dialog.Proposal{wb}}
	if ok, err := (&modelRunner{}).scopeProceeds(t.Context(), "开工", one, &dialog.ProposalScope{Items: []dialog.Proposal{wb, twin}}, true); ok || err != nil {
		t.Fatalf("a colliding title must not cover two prior items: ok=%v err=%v", ok, err)
	}
	// Two prior items sharing a title, both resubmitted with their local IDs:
	// covered.
	both := &dialog.ProposalScope{Items: []dialog.Proposal{wb, twin}}
	if ok, err := (&modelRunner{}).scopeProceeds(t.Context(), "开工", both, &dialog.ProposalScope{Items: []dialog.Proposal{wb, twin}}, true); !ok || err != nil {
		t.Fatalf("an unambiguous full carry with colliding titles must proceed: ok=%v err=%v", ok, err)
	}
	// A click cannot authorize an expanded item set: prior plus an extra.
	extra := dialog.Proposal{LocalID: "new", Title: "新内容", Body: "D"}
	expanded := &dialog.ProposalScope{Items: []dialog.Proposal{wb, extra}}
	if ok, err := (&modelRunner{}).scopeProceeds(t.Context(), "开工", expanded, &dialog.ProposalScope{Items: []dialog.Proposal{wb}}, true); ok || err != nil {
		t.Fatalf("a click must not authorize an expanded item set: ok=%v err=%v", ok, err)
	}
}

// --- #957: typed scope dispositions on ordinary rounds ---

// nominationScript builds a fake model CLI whose discussion invocation
// nominates the round via the non-authoritative cv_scope_change marker and
// whose isolated verifier invocation records cv_scope_disposition with the
// same judgment: only a nominated round pays the confirming verifier, and
// only its verdict types the outcome.
func nominationScript(t *testing.T, judgment string, reply string) string {
	t.Helper()
	disposition := issueTestRPC(t, 1, "cv_scope_disposition", `{"disposition":"`+judgment+`"}`)
	candidate := issueTestRPC(t, 2, "cv_scope_change", `{"disposition":"`+judgment+`"}`)
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Judge only whether\"*)\n")
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(disposition) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' " + issueTestShellQuote(reply) + "\n    ;;\n")
	b.WriteString("  *\"Pending Scope\"*)\n")
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(candidate) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' " + issueTestShellQuote(reply) + "\n    ;;\n")
	b.WriteString("  *)\n    printf '%s' '好的。'\n    ;;\nesac\n")
	return issueTestWriteScript(t, "model.sh", b.String())
}

// dispositionScript builds a fake model CLI whose every invocation calls
// cv_scope_disposition with the given judgment before replying: the
// discussion chain treats the unknown tool as a refused call and ends with
// the plain reply, while the isolated disposition invoke records it.
func dispositionScript(t *testing.T, judgment string, reply string) string {
	t.Helper()
	payload := issueTestRPC(t, 1, "cv_scope_disposition", `{"disposition":"`+judgment+`"}`)
	var b strings.Builder
	b.WriteString("cat >/dev/null\n")
	b.WriteString("curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("printf '%s' " + issueTestShellQuote(reply) + "\n")
	return issueTestWriteScript(t, "model.sh", b.String())
}

func pendingScopeRequest(t *testing.T, text string) (dialog.Request, *dialog.ProposalScope) {
	t.Helper()
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem("workbench"))}}
	q := capableRequest("scope-disposition", dialog.Message{ID: "m-disp", Role: "user", Text: text})
	q.ProposalScope = &scope
	return q, &scope
}

// An ordinary follow-up question keeps the exact stored scope with its
// version: the start entry stays valid and nothing is written.
func TestScopeFollowUpQuestionKeepsScopeAndVersion(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	h := issueTestHandler(t, srv, dispositionScript(t, "kept", "成本主要在模型调用，和范围无关。"))
	q, scope := pendingScopeRequest(t, "这个大概要花多少钱？")
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("an ordinary question must not write: %+v", creates)
	}
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeKept || resp.Scope.Authorized {
		t.Fatalf("an ordinary follow-up must keep the scope: %+v", resp.Scope)
	}
	if resp.Scope.Scope == nil || resp.Scope.Scope.Version != scope.Version || len(resp.Scope.Scope.Items) != 2 {
		t.Fatalf("the kept scope must be the exact stored scope with its version: %+v", resp.Scope.Scope)
	}
	if resp.Draft != nil {
		t.Fatalf("keeping the scope must not produce a legacy draft: %+v", resp.Draft)
	}
}

// An explicit deferral pauses the scope: the content stays recoverable but
// the start entry must be invalidated (Authorized stays false).
func TestScopeExplicitPauseInvalidatesStartEntry(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	h := issueTestHandler(t, srv, nominationScript(t, "paused", "好的，那我们先停一下。"))
	q, _ := pendingScopeRequest(t, "先暂停吧，下周再继续")
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopePaused || resp.Scope.Authorized {
		t.Fatalf("an explicit deferral must pause the scope: %+v", resp.Scope)
	}
	if resp.Scope.Scope == nil || len(resp.Scope.Scope.Items) != 2 {
		t.Fatalf("the paused scope must stay recoverable: %+v", resp.Scope.Scope)
	}
}

// An explicit withdrawal invalidates the scope: no scope is carried and no
// authorization is possible.
func TestScopeExplicitWithdrawalInvalidatesScope(t *testing.T) {
	_, srv := newIssueTestBackend(t, "demo")
	h := issueTestHandler(t, srv, nominationScript(t, "invalidated", "明白了，这个方案我们不要了。"))
	q, _ := pendingScopeRequest(t, "算了，这两项都不做了")
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeInvalid || resp.Scope.Authorized || resp.Scope.Scope != nil {
		t.Fatalf("an explicit withdrawal must invalidate the scope: %+v", resp.Scope)
	}
}

// --- #957: rename and same-name divergence matching ---

// Coverage semantics: a renamed item with unchanged content still covers
// its prior item through the local ID; a same-name item with divergent
// content never covers it; a decision filled in on a previously undecided
// item is not divergence, while changing a decided item's reuse target is.
func TestScopeItemCoversRenameAndDivergence(t *testing.T) {
	prior := []dialog.Proposal{
		{LocalID: "wb", Title: "工作台改造", Body: "B1", DependsOn: []string{"ops"}},
		{LocalID: "ops", Title: "运维区改造", Body: "B2"},
		{LocalID: "dup", Title: "查重项", Body: "B3", Decision: dialog.ProposalDecisionReuse, Reuse: "100"},
	}
	cases := []struct {
		name string
		cur  dialog.Proposal
		want bool
	}{
		{"renamed title keeps coverage", dialog.Proposal{LocalID: "wb", Title: "工作台改造（更名）", Body: "B1", DependsOn: []string{"ops"}}, true},
		{"same name divergent body rejected", dialog.Proposal{LocalID: "ops", Title: "运维区改造", Body: "B2-改"}, false},
		{"dependency change diverges", dialog.Proposal{LocalID: "wb", Title: "工作台改造", Body: "B1"}, false},
		{"decision filled on undecided item", dialog.Proposal{LocalID: "ops", Title: "运维区改造", Body: "B2", Decision: dialog.ProposalDecisionReuse, Reuse: "101"}, true},
		{"decided reuse target change diverges", dialog.Proposal{LocalID: "dup", Title: "查重项", Body: "B3", Decision: dialog.ProposalDecisionReuse, Reuse: "101"}, false},
	}
	m := &modelRunner{}
	for _, tc := range cases {
		if got := scopeItemCovers(tc.cur, prior[0]); tc.cur.LocalID == "wb" && got != tc.want {
			t.Fatalf("%s: wb cover = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !scopeItemCovers(cases[3].cur, prior[1]) {
		t.Fatalf("decision fill on undecided item must keep coverage")
	}
	if scopeItemCovers(cases[4].cur, prior[2]) {
		t.Fatalf("a changed reuse target must break coverage")
	}
	if !scopeItemCovers(dialog.Proposal{LocalID: "ops", Title: "运维区改造", Body: "B2"}, prior[1]) {
		t.Fatalf("identical content must cover")
	}
	if ok, err := m.scopeProceeds(t.Context(), "开工", &dialog.ProposalScope{Items: prior[:1]}, &dialog.ProposalScope{Items: prior[:1]}, true); !ok || err != nil {
		t.Fatalf("identical scope must proceed: ok=%v err=%v", ok, err)
	}
}

// A clicked start whose submission renamed an item but kept its content
// executes the exact carried scope: the rename never blocks the start.
func TestClickedRenameStillExecutesStoredScope(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	renamed := jsonItem(t, scopeWorkbenchItem("", ""))
	renamed.Title = "拆分工作台改造（更名）"
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{renamed, jsonItem(t, scopeOpsItem("workbench"))}}
	q := startRequest("scope-click-rename")
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("the group handoff must not write on the Intake side: %+v", creates)
	}
	if resp.Scope == nil || !resp.Scope.Authorized || resp.Scope.Disposition != dialog.ScopeKept {
		t.Fatalf("a rename of unchanged content must still hand off as kept: %+v", resp.Scope)
	}
}

// A same-name divergent submission without an explicit adjustment is
// refused with the divergence refusal; on a click the stored scope and its
// start entry stay executable.
func TestClickedSameNameDivergentRefusedKeepsEntry(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	opsDiverged := `{"local_id":"ops","title":"拆分运维区改造","body":"## Goal\n- 运维区改成别的目标","depends_on":["workbench"]}`
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""), opsDiverged)},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem("workbench"))}}
	q := startRequest("scope-click-divergent")
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a divergent submission must not write: %+v", creates)
	}
	if !strings.Contains(resp.Question, "同名提案内容不一致") || !strings.Contains(resp.Question, "没有创建任何工单") {
		t.Fatalf("the refusal must name the same-name divergence: %+v", resp)
	}
	if resp.ProposalScope == nil || resp.ProposalScope.Version != 0 || len(resp.ProposalScope.Items) != 2 {
		t.Fatalf("the prior scope must survive verbatim as context: %+v", resp.ProposalScope)
	}
	if resp.Scope == nil || resp.Scope.Disposition != dialog.ScopeKept || resp.Scope.Authorized {
		t.Fatalf("a click keeps the stored scope executable: %+v", resp.Scope)
	}
}

// An explicitly authorized same-name adjustment proceeds as a verified
// replacement: the complete new scope is handed off for execution.
func TestAuthorizedDivergentAdjustmentHandsOffReplacement(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	opsAdjusted := `{"local_id":"ops","title":"拆分运维区改造","body":"## Goal\n- 运维区拆分，含告警验收","depends_on":["workbench"]}`
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""), opsAdjusted)},
		{name: "cv_authorize_issue", args: `{}`},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem("workbench"))}}
	q := capableRequest("scope-adjust",
		dialog.Message{ID: "m-adjust", Role: "user", Text: "运维区正文改成含告警验收，其他不变，确认调整并开工"})
	q.ProposalScope = &scope
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("the group handoff must not write on the Intake side: %+v", creates)
	}
	if resp.Scope == nil || !resp.Scope.Authorized || resp.Scope.Disposition != dialog.ScopeReplaced {
		t.Fatalf("an authorized adjustment must hand off a replacement: %+v", resp.Scope)
	}
	if resp.Scope.Scope == nil || len(resp.Scope.Scope.Items) != 2 || resp.Scope.Scope.Items[1].Body != "## Goal\n- 运维区拆分，含告警验收" {
		t.Fatalf("the replacement must carry the exact adjusted content: %+v", resp.Scope.Scope)
	}
}
