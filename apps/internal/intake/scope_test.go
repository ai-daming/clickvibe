package intake

import (
	"context"
	"encoding/json"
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

// An authorized start on a multi-item scope must not partially execute the
// first item and must not report success: the truthful pending reply keeps
// the whole scope as a preview.
func TestScopeStartGroupRefusesPartialExecution(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: scopeItemArgs(scopeWorkbenchItem("", ""), scopeOpsItem("workbench"))},
	}, "已提交建单请求。")
	h := issueTestHandler(t, srv, script)
	resp := issueTestPostOK(t, h, issueTestToken, startRequest("scope-start-group"))
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("group start must not write any issue: %+v", creates)
	}
	if !strings.Contains(resp.Question, "没有创建任何工单") || !strings.Contains(resp.Question, "第一项") {
		t.Fatalf("refusal must state no creation and no first-item execution: %+v", resp)
	}
	if resp.ProposalScope == nil || len(resp.ProposalScope.Items) != 2 || resp.ProposalScope.Version != 1 {
		t.Fatalf("the confirmed scope must survive as a preview: %+v", resp.ProposalScope)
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
	if !strings.Contains(resp.Question, "没有创建任何工单") {
		t.Fatalf("changed refusal must state that nothing was written: %+v", resp)
	}
	if resp.ProposalScope != nil || resp.Draft != nil {
		t.Fatalf("no scope may be materialized from a stale comparison: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("stale snapshot round must not write: %+v", creates)
	}
}

// A capable caller confirming a multi-item preview is refused without
// writes: confirmation is not a group execution, and nothing shrinks.
func TestConfirmGroupScopeRefusesWrites(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	items := []protocol.Item{issueTestItem("100", "已有工单", "已有")}
	backend.setItems("demo", items...)
	scope := dialog.ProposalScope{
		Version: 1, IssueDigest: issueDigest(items),
		Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))},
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
	if !strings.Contains(resp.Question, "没有创建任何工单") || !strings.Contains(resp.Question, "第一项") {
		t.Fatalf("group confirm refusal must be truthful: %+v", resp)
	}
}

// A capable caller confirming a single-item scope reuses the legacy
// one-issue write path unchanged.
func TestConfirmSingleItemScopeWritesLegacyPath(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", ""))}}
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
	resp := issueTestPostOK(t, h, issueTestToken, q)
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	judge := string(raw)
	if !strings.Contains(judge, "拆分工作台改造") || !strings.Contains(judge, "拆分运维区改造") ||
		!strings.Contains(judge, "drop") || !strings.Contains(judge, "exactly this submitted scope") {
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
// be declared and a discussion-context scope (version 0) is not valid input.
func TestHandlerRejectsScopeWithoutCapabilityOrVersion(t *testing.T) {
	h := Handler(Config{}, "private")
	for _, body := range []string{
		`{"scope":"s","project":"p","next_version":1,"proposal_scope":{"version":1,"items":[{"local_id":"a","title":"t","body":"b"}]},"messages":[{"role":"user","text":"hi"}]}`,
		`{"scope":"s","project":"p","next_version":1,"capabilities":["proposal_scope_v1"],"proposal_scope":{"version":0,"items":[{"local_id":"a","title":"t","body":"b"}]},"messages":[{"role":"user","text":"hi"}]}`,
		`{"scope":"s","project":"p","next_version":1,"capabilities":["proposal_scope_v1"],"confirm":true,"proposal_scope":{"version":1,"items":[{"local_id":"a","title":"t","body":"b"}]}}`,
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
	scope := dialog.ProposalScope{Version: 1, Items: []dialog.Proposal{jsonItem(t, scopeWorkbenchItem("", "")), jsonItem(t, scopeOpsItem(""))}}
	q := capableRequest("scope-followup",
		dialog.Message{ID: "m-followup", Role: "user", Text: "工作台那张沿用 #100"})
	q.ProposalScope = &scope
	t.Setenv("PROMPT_DUMP", dump)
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
