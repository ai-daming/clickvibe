package intake

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// guardPass builds a handler whose Call always succeeds with reply while
// recording the arguments it actually received after the guard stripped
// its operations marker.
func guardPass(reply modeltools.Result, seen *[]string) modeltools.Handler {
	return modeltools.Handler{Call: func(_ string, _ string, args json.RawMessage) modeltools.Result {
		*seen = append(*seen, string(args))
		return reply
	}}
}

// guardObserve runs one observed call and returns the reply the model sees.
func guardObserve(t *testing.T, g *roundGuard, name, args string, reply modeltools.Result, seen *[]string) modeltools.Result {
	t.Helper()
	h := g.observeTools(guardPass(reply, seen), nil)
	return h.Call("1", name, json.RawMessage(args))
}

func TestSplitDeclaredOpsStripsMarker(t *testing.T) {
	raw := json.RawMessage(`{"path":"docs/a.md","operations":["draft","create","bogus"]}`)
	stripped, ops := splitDeclaredOps(raw)
	var m map[string]any
	if err := json.Unmarshal(stripped, &m); err != nil {
		t.Fatalf("stripped args invalid: %v", err)
	}
	if _, ok := m["operations"]; ok {
		t.Fatalf("operations marker must be stripped before dispatch: %s", stripped)
	}
	if m["path"] != "docs/a.md" {
		t.Fatalf("other arguments must survive: %s", stripped)
	}
	if len(ops) != 2 || ops[0] != "draft" || ops[1] != "create" {
		t.Fatalf("unexpected declared operations %v", ops)
	}
	stripped2, ops2 := splitDeclaredOps(json.RawMessage(`{"path":"p"}`))
	if string(stripped2) != `{"path":"p"}` || ops2 != nil {
		t.Fatalf("undeclared args must pass through unchanged: %s %v", stripped2, ops2)
	}
	if _, ops3 := splitDeclaredOps(json.RawMessage(`not json`)); ops3 != nil {
		t.Fatalf("malformed args must pass through: %v", ops3)
	}
}

// An ordinary exploratory read failure is a side observation: it never
// blocks draft or create. Required archive gaps from recovery block both.
func TestRoundGuardSideFailureVersusRequiredGap(t *testing.T) {
	g := newRoundGuard(recoveredContext{})
	var seen []string
	guardObserve(t, g, "cv_read", `{"path":"docs/unrelated.md"}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	if g.blocking("draft") || g.blocking("create") {
		t.Fatalf("undeclared side failure must not block: %+v", g.failures)
	}

	rec := newRoundGuard(recoveredContext{Blocking: []string{"归档证据回查失败：测试"}})
	if !rec.blocking("draft") || !rec.blocking("create") {
		t.Fatal("required archive gap must block both operations")
	}
	// The side failure stays visible for honesty without becoming a block.
	if reply := rec.reply("create"); !strings.Contains(reply, "归档证据回查失败") {
		t.Fatalf("required gap must be named: %s", reply)
	}
}

func TestRoundGuardDeclaredGapIsOperationSpecific(t *testing.T) {
	var seen []string
	mk := func(ops string) *roundGuard {
		g := newRoundGuard(recoveredContext{})
		guardObserve(t, g, "cv_read", `{"path":"docs/a.md","operations":`+ops+`}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
		return g
	}
	g := mk(`["create"]`)
	if !g.blocking("create") {
		t.Fatal("declared create gap must block create")
	}
	if g.blocking("draft") {
		t.Fatal("declared create gap must not block draft")
	}
	d := mk(`["draft"]`)
	if !d.blocking("draft") || d.blocking("create") {
		t.Fatalf("draft-only declaration must block draft only: %+v", d.failures)
	}
	b := mk(`["draft","create"]`)
	if !b.blocking("draft") || !b.blocking("create") {
		t.Fatal("both-operation declaration must block both")
	}
}

func TestRoundGuardRetryResolvesDeclaredGap(t *testing.T) {
	g := newRoundGuard(recoveredContext{})
	var seen []string
	guardObserve(t, g, "cv_read", `{"path":"a.go","operations":["create"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	if !g.blocking("create") {
		t.Fatal("declared gap must block before retry")
	}
	guardObserve(t, g, "cv_read", `{"path":"a.go","operations":["create"]}`, modeltools.Reply("content", nil), &seen)
	if g.blocking("create") || g.blocking("draft") {
		t.Fatal("successful same-target retry must resolve the gap")
	}
	// A retry that resolves the gap leaves no stale note behind.
	if reply := g.reply("create"); strings.Contains(reply, "a.go") {
		t.Fatalf("resolved gap must not appear in the reply: %s", reply)
	}
}

// Alternative proof: a successful cv_search that actually returned matched
// lines from the same path resolves a declared cv_read gap. Unrelated
// successes — a different path, a path-less search result, or a success
// recorded before the failure — resolve nothing.
func TestRoundGuardAlternativeProofVersusUnrelatedSuccess(t *testing.T) {
	g := newRoundGuard(recoveredContext{})
	var seen []string
	// Unrelated success happens first: it must not pre-resolve anything.
	guardObserve(t, g, "cv_read", `{"path":"other.go"}`, modeltools.Reply("other", nil), &seen)
	guardObserve(t, g, "cv_search", `{"query":"x"}`, modeltools.Reply("other.go:5:hit\n", nil), &seen)
	guardObserve(t, g, "cv_read", `{"path":"a.go","operations":["create"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	if !g.blocking("create") {
		t.Fatal("unrelated earlier successes must not resolve the declared gap")
	}
	// A successful search that carries no matched lines from a.go is still
	// not proof for the failed read of a.go.
	guardObserve(t, g, "cv_search", `{"query":"y"}`, modeltools.Reply("other.go:9:hit\n", nil), &seen)
	if !g.blocking("create") {
		t.Fatal("a search without the failed path must not resolve the gap")
	}
	// Real matched content from a.go is provable same-fact verification.
	guardObserve(t, g, "cv_search", `{"query":"a"}`, modeltools.Reply("a.go:12:hit\n", nil), &seen)
	if g.blocking("create") {
		t.Fatal("searched matched lines from the same path must resolve the declared read gap")
	}

	// Search gaps resolve only through an identical successful retry.
	s := newRoundGuard(recoveredContext{})
	guardObserve(t, s, "cv_search", `{"query":"auth","operations":["draft"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	guardObserve(t, s, "cv_search", `{"query":"login"}`, modeltools.Reply("a.go:1:hit\n", nil), &seen)
	if !s.blocking("draft") {
		t.Fatal("a substitute query must not resolve a declared search gap")
	}
	guardObserve(t, s, "cv_search", `{"query":"auth"}`, modeltools.Reply("a.go:2:hit\n", nil), &seen)
	if s.blocking("draft") {
		t.Fatal("identical successful retry must resolve the declared search gap")
	}
}

func TestRoundGuardReplyNamesOperationAndSideFailures(t *testing.T) {
	g := newRoundGuard(recoveredContext{Blocking: []string{"归档证据回查失败：测试"}})
	var seen []string
	guardObserve(t, g, "cv_read", `{"path":"docs/a.md","operations":["create"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	guardObserve(t, g, "cv_files", `{"filter":"docs"}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	reply := g.reply("create")
	if !strings.Contains(reply, "本轮未创建工单") || strings.Contains(reply, "本轮未提交草稿：") {
		t.Fatalf("create reply must name the creation pause: %s", reply)
	}
	if !strings.Contains(reply, "docs/a.md") || strings.Contains(reply, "列出项目文件失败") {
		t.Fatalf("reply must list the declared create gap and not the undeclared side failure: %s", reply)
	}
	if !strings.Contains(reply, "归档证据回查失败") {
		t.Fatalf("required archive gap must appear: %s", reply)
	}
	if !strings.Contains(reply, "旁支读取失败") || !strings.Contains(reply, "不影响本次提交") {
		t.Fatalf("tolerated side failures must be reported honestly: %s", reply)
	}
	d := g.reply("draft")
	if !strings.Contains(d, "本轮未提交草稿") || strings.Contains(d, "docs/a.md") {
		t.Fatalf("draft reply must not carry create-declared gaps: %s", d)
	}
	if s := g.reply("create"); !strings.HasSuffix(strings.Split(s, "。")[0], "本轮未创建工单，也未提交新的草稿") && !strings.Contains(s, "本轮未创建工单，也未提交新的草稿：") {
		t.Fatalf("unexpected create reply shape: %s", s)
	}
}

// --- Real draft/create tool entry paths through the round handler. ---

// A declared required-evidence read that still fails at the creation entry
// pauses the create: no issue is written and the user sees the bounded gap.
func TestCreateEntryBlockedByDeclaredUnresolvedRead(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{"docs/note.md": "note", "code/main.go": "package main"})
	backend.setFailSourcePath("docs/note.md")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_read", args: `{"path":"docs/note.md","operations":["create"]}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}, "已创建工单 fake-1。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-guard-create", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-guard-create", Role: "user", Text: "开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !strings.Contains(resp.Question, "未创建工单") || !strings.Contains(resp.Question, "docs/note.md") {
		t.Fatalf("blocked create must name the declared gap truthfully: %+v", resp)
	}
	if strings.Contains(resp.Question, "已创建工单") {
		t.Fatalf("blocked round must not confirm creation: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("blocked create must not write an issue: %+v", creates)
	}
}

// The same failed read declared before cv_prepare_issue still blocks: the
// declaration, not the preparation order, decides criticality.
func TestDeclaredReadFailureBeforePrepareStillBlocksCreate(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{"docs/note.md": "note"})
	backend.setFailSourcePath("docs/note.md")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_read", args: `{"path":"docs/note.md","operations":["draft","create"]}`},
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}, "已提交。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-guard-early", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-guard-early", Role: "user", Text: "开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !strings.Contains(resp.Question, "未创建工单") || !strings.Contains(resp.Question, "docs/note.md") {
		t.Fatalf("critical failure before prepare must still pause the create: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("blocked create must not write an issue: %+v", creates)
	}
}

// The identical failed read without the operations declaration is an
// ordinary side read: after a successful retry it never blocks, and the
// creation completes.
func TestUnrelatedReadFailureDoesNotBlockCreate(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{"docs/note.md": "note", "code/main.go": "package main"})
	backend.setFailSourcePath("docs/note.md")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_read", args: `{"path":"docs/note.md"}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}, "已提交，工单已创建。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-guard-side", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-guard-side", Role: "user", Text: "开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if strings.Contains(resp.Question, "未创建工单") {
		t.Fatalf("undeclared side failure must not pause the create: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 1 {
		t.Fatalf("create must proceed past a side read failure: %+v", creates)
	}
}

// A resolved declared gap — failed first, then verified through a
// successful search that returns matched lines from the same path — lets
// the draft entry through with the draft intact.
func TestDraftEntryProceedsWhenDeclaredGapResolvedByAlternative(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{"code/auth.go": "package auth", "docs/note.md": "note"})
	backend.setFailSourcePath("docs/note.md")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_read", args: `{"path":"docs/note.md","operations":["draft"]}`},
		{name: "cv_search", args: `{"query":"note"}`},
		{name: "cv_draft", args: issueTestDraftJSON},
	}, "草稿已生成，等待确认。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-guard-draft", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-guard-draft", Role: "user", Text: "先给我一份草稿"}},
	}
	code, raw := issueTestPost(t, h, issueTestToken, q)
	if code != http.StatusOK {
		t.Fatalf("draft must proceed once the declared gap is resolved, got %d body %s", code, raw)
	}
	var resp dialog.Response
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if resp.Draft == nil {
		t.Fatalf("resolved declared gap must let the draft through: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a draft round must not create an issue: %+v", creates)
	}
}
