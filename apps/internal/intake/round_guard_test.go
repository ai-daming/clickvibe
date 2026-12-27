package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"unicode/utf8"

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

// Alternative proof: a cv_search declared for the same operation that
// actually returned matched lines from the same path resolves a declared
// cv_read gap. Unrelated successes — a different path, a path-less search
// result, an undeclared search, a search declared only for another
// operation, or a success recorded before the failure — resolve nothing.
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
	// An undeclared search that shares only the path and a late line is not
	// proof: nobody asserted it addresses the fact the declared read sought.
	guardObserve(t, g, "cv_search", `{"query":"unrelated"}`, modeltools.Reply("a.go:40:hit\n", nil), &seen)
	if !g.blocking("create") {
		t.Fatal("an undeclared same-path search hit must not resolve the gap")
	}
	// A search declared for another operation only is scoped away.
	guardObserve(t, g, "cv_search", `{"query":"unrelated2","operations":["draft"]}`, modeltools.Reply("a.go:41:hit\n", nil), &seen)
	if !g.blocking("create") {
		t.Fatal("a draft-declared search must not resolve a create-only gap")
	}
	// Real proof: a search declared for the same operation whose matched
	// content from a.go reaches the model.
	guardObserve(t, g, "cv_search", `{"query":"a","operations":["create"]}`, modeltools.Reply("a.go:12:hit\n", nil), &seen)
	if g.blocking("create") {
		t.Fatal("declared same-fact search lines from the same path must resolve the declared read gap")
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

// Repeated failed declarations of one target accumulate: an earlier
// "draft" declaration survives a later retry that declares only
// "create" (union), and the failure stays a gap for both operations.
func TestRoundGuardRepeatedDeclarationsAccumulateOps(t *testing.T) {
	g := newRoundGuard(recoveredContext{})
	var seen []string
	guardObserve(t, g, "cv_read", `{"path":"a.go","operations":["draft"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	if !g.blocking("draft") || g.blocking("create") {
		t.Fatalf("initial declaration must block draft only: %+v", g.failures)
	}
	guardObserve(t, g, "cv_read", `{"path":"a.go","operations":["create"]}`, modeltools.Reply("", errors.New("again")), &seen)
	if !g.blocking("draft") || !g.blocking("create") {
		t.Fatal("failed retry with a different operation must union with the earlier declaration, not overwrite it")
	}
	// A successful retry still resolves the whole accumulated gap.
	guardObserve(t, g, "cv_read", `{"path":"a.go"}`, modeltools.Reply("content", nil), &seen)
	if g.blocking("draft") || g.blocking("create") {
		t.Fatal("same-target success must resolve the accumulated gap")
	}
}

// A failed retry without the marker, or with a malformed marker, must not
// silently clear a valid existing gap.
func TestRoundGuardUndeclaredOrMalformedRetryKeepsGap(t *testing.T) {
	g := newRoundGuard(recoveredContext{})
	var seen []string
	guardObserve(t, g, "cv_read", `{"path":"a.go","operations":["create"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	guardObserve(t, g, "cv_read", `{"path":"a.go"}`, modeltools.Reply("", errors.New("again")), &seen)
	if !g.blocking("create") {
		t.Fatal("undeclared failed retry must not erase the earlier declaration")
	}
	guardObserve(t, g, "cv_read", `{"path":"a.go","operations":"create"}`, modeltools.Reply("", errors.New("again")), &seen)
	if !g.blocking("create") {
		t.Fatal("malformed operations marker must not clear a valid existing gap")
	}
}

// cv_read targets are (path, normalized start): a success at one start
// proves nothing about a failed read of different lines of the same file,
// and absent start is the same target as start 1.
func TestRoundGuardReadStartIsPartOfTarget(t *testing.T) {
	g := newRoundGuard(recoveredContext{})
	var seen []string
	guardObserve(t, g, "cv_read", `{"path":"a.go","start":300,"operations":["create"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	if !g.blocking("create") {
		t.Fatal("declared ranged read failure must block")
	}
	// Same path, different start: not the same target, resolves nothing.
	guardObserve(t, g, "cv_read", `{"path":"a.go","start":1}`, modeltools.Reply("top of file", nil), &seen)
	guardObserve(t, g, "cv_read", `{"path":"a.go"}`, modeltools.Reply("whole file", nil), &seen)
	if !g.blocking("create") {
		t.Fatal("a success of a different start must not resolve the failed ranged read")
	}
	// Identical normalized target resolves.
	guardObserve(t, g, "cv_read", `{"path":"a.go","start":300}`, modeltools.Reply("line 300 onwards", nil), &seen)
	if g.blocking("create") {
		t.Fatal("successful identical ranged retry must resolve the gap")
	}

	// Absent start and start 1 are one normalized target.
	n := newRoundGuard(recoveredContext{})
	guardObserve(t, n, "cv_read", `{"path":"b.go","operations":["draft"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	guardObserve(t, n, "cv_read", `{"path":"b.go","start":1}`, modeltools.Reply("content", nil), &seen)
	if n.blocking("draft") {
		t.Fatal("absent start and start 1 must be the same normalized target")
	}
}

// Search substitution proof must reach the particular requested location
// AND be declared for the same operation: a matched line before the read's
// start is a false positive, an undeclared hit shares nothing, and a
// matched line at or after the start from a same-operation search
// resolves it — scoped to the operations it declared.
func TestRoundGuardSearchProofReachesRequestedLines(t *testing.T) {
	g := newRoundGuard(recoveredContext{})
	var seen []string
	guardObserve(t, g, "cv_read", `{"path":"a.go","start":300,"operations":["create"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	// False positive: real matched content of a.go, but at line 12 — not
	// the lines the failed read asked for.
	guardObserve(t, g, "cv_search", `{"query":"x","operations":["create"]}`, modeltools.Reply("a.go:12:hit\n", nil), &seen)
	if !g.blocking("create") {
		t.Fatal("a matched line before the read's start must not resolve the gap")
	}
	// Real proof: a declared same-operation matched line inside the range.
	guardObserve(t, g, "cv_search", `{"query":"y","operations":["create"]}`, modeltools.Reply("a.go:312:hit\n", nil), &seen)
	if g.blocking("create") {
		t.Fatal("a declared matched line at or after the read's start must resolve the gap")
	}
	// Same proof for a full-file read (absent start): any matched line of a
	// same-operation declared search works.
	f := newRoundGuard(recoveredContext{})
	guardObserve(t, f, "cv_read", `{"path":"c.go","operations":["draft"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	guardObserve(t, f, "cv_search", `{"query":"z","operations":["draft"]}`, modeltools.Reply("c.go:7:hit\n", nil), &seen)
	if f.blocking("draft") {
		t.Fatal("a declared matched line anywhere proves coverage for a full-file read")
	}
}

// Search proof is scoped per operation: a search declared for only one of
// a gap's accumulated operations resolves the gap for that operation and
// leaves the other operation blocked; a later exploratory failure of the
// same target cannot reopen the resolved operation.
func TestRoundGuardSearchProofScopedPerOperation(t *testing.T) {
	g := newRoundGuard(recoveredContext{})
	var seen []string
	guardObserve(t, g, "cv_read", `{"path":"a.go","start":30,"operations":["draft","create"]}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	if !g.blocking("draft") || !g.blocking("create") {
		t.Fatal("accumulated gap must block both operations")
	}
	guardObserve(t, g, "cv_search", `{"query":"q","operations":["create"]}`, modeltools.Reply("a.go:35:hit\n", nil), &seen)
	if g.blocking("create") {
		t.Fatal("create-declared proof must resolve the create side")
	}
	if !g.blocking("draft") {
		t.Fatal("draft side must stay blocked: the proof was not declared for draft")
	}
	// A later exploratory failure of the same target must not reopen the
	// resolved create side.
	guardObserve(t, g, "cv_read", `{"path":"a.go","start":30}`, modeltools.Reply("", context.DeadlineExceeded), &seen)
	if g.blocking("create") {
		t.Fatal("a later exploratory failure must not reopen the resolved create side")
	}
	if !g.blocking("draft") {
		t.Fatal("the failed retry must not clear the still-open draft side")
	}
}

// The user-visible gap diagnostic is bounded in total: many distinct gaps
// are named only up to a fixed cap, the rest are counted, and each named
// gap keeps its useful cause.
func TestRoundGuardReplyBoundsTotalDiagnostic(t *testing.T) {
	g := newRoundGuard(recoveredContext{})
	var seen []string
	for i := 0; i < maxReplyGaps+3; i++ {
		guardObserve(t, g, "cv_read", fmt.Sprintf(`{"path":"p%d.md","operations":["create"]}`, i), modeltools.Reply("", fmt.Errorf("boom %d", i)), &seen)
	}
	reply := g.reply("create")
	named := 0
	for i := 0; i < maxReplyGaps+3; i++ {
		if strings.Contains(reply, fmt.Sprintf("p%d.md", i)) {
			named++
		}
	}
	if named != maxReplyGaps {
		t.Fatalf("reply must name exactly %d gaps, named %d: %s", maxReplyGaps, named, reply)
	}
	if !strings.Contains(reply, "未逐条列出") {
		t.Fatalf("omitted gaps must be counted honestly: %s", reply)
	}
	if !strings.Contains(reply, "boom 0") {
		t.Fatalf("named gaps must keep their cause: %s", reply)
	}
	if utf8.RuneCountInString(reply) > 8*502+800 {
		t.Fatalf("total diagnostic must stay bounded: %d runes", utf8.RuneCountInString(reply))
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

// A same-path but unrelated search must not satisfy a declared critical
// read gap: the search matches code/auth.go only at line 1, while the
// declared read asked for start=30, so the creation stays paused.
func TestCreateEntrySamePathUnrelatedSearchDoesNotResolveGap(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{"code/auth.go": "placeholder\n" + strings.Repeat("auth line\n", 39)})
	backend.setFailSourcePath("code/auth.go")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_read", args: `{"path":"code/auth.go","start":30,"operations":["create"]}`},
		{name: "cv_search", args: `{"query":"placeholder"}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}, "已创建工单 fake-1。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-guard-samepath", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-guard-samepath", Role: "user", Text: "开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !strings.Contains(resp.Question, "未创建工单") || !strings.Contains(resp.Question, "code/auth.go") {
		t.Fatalf("a same-path search that never reaches start=30 must not resolve the gap: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("unresolved declared gap must not write an issue: %+v", creates)
	}
}

// A satisfied declared gap stays satisfied: after the failed declared read
// is resolved through reaching search proof, a later exploratory (undeclared)
// failure on the same target must not reopen the gap, and the creation
// completes with exactly one write.
func TestCreateEntryLaterExploratoryFailureDoesNotReopenResolvedGap(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{"code/auth.go": "placeholder\n" + strings.Repeat("auth line\n", 39)})
	backend.setFailSourcePath("code/auth.go")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_read", args: `{"path":"code/auth.go","start":30,"operations":["create"]}`},
		{name: "cv_search", args: `{"query":"auth line","operations":["create"]}`},
		{name: "cv_read", args: `{"path":"code/auth.go","start":30}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}, "已提交，工单已创建。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-guard-reopen", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-guard-reopen", Role: "user", Text: "开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if strings.Contains(resp.Question, "未创建工单") {
		t.Fatalf("a later exploratory failure must not reopen a satisfied gap: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 1 {
		t.Fatalf("resolved gap plus later side failure must allow exactly one create: %+v", creates)
	}
}

// The remaining false positive: a failed declared cv_read(path, start=30)
// followed by an undeclared cv_search that hits unrelated content of the
// same file at a line >= 30 must not delete the gap. A search that merely
// shares the path and a late line was never declared as evidence for the
// creation, so it proves nothing about the fact the declared read sought.
func TestCreateEntryUndeclaredSearchHitCannotResolveGap(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{"code/auth.go": strings.Repeat("filler\n", 45) + "todo comment\n"})
	backend.setFailSourcePath("code/auth.go")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_read", args: `{"path":"code/auth.go","start":30,"operations":["create"]}`},
		{name: "cv_search", args: `{"query":"todo"}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}, "已创建工单 fake-1。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-guard-undeclared", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-guard-undeclared", Role: "user", Text: "开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !strings.Contains(resp.Question, "未创建工单") || !strings.Contains(resp.Question, "code/auth.go") {
		t.Fatalf("an undeclared search hit at a late line of the same file must not resolve the declared gap: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("unresolved declared gap must not write an issue: %+v", creates)
	}
}

// Relevant alternate proof — a search the model itself declared for the
// same operation, returning matched lines from the declared path at or
// beyond the requested start — lets the corresponding create entry through
// with exactly one write.
func TestCreateEntryRelevantAlternativeProofAllowsWrite(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setSource(map[string]string{"code/auth.go": "placeholder\n" + strings.Repeat("auth line\n", 39), "docs/note.md": "note"})
	backend.setFailSourcePath("code/auth.go")
	script := issueTestToolScript(t, []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_read", args: `{"path":"code/auth.go","start":30,"operations":["create"]}`},
		{name: "cv_search", args: `{"query":"auth line","operations":["create"]}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	}, "已提交，工单已创建。")
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-guard-altproof", Project: "demo", NextVersion: 1, Start: true,
		Messages: []dialog.Message{{ID: "m-guard-altproof", Role: "user", Text: "开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if strings.Contains(resp.Question, "未创建工单") {
		t.Fatalf("relevant alternate proof must allow the create: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 1 {
		t.Fatalf("resolved declared gap must allow exactly one create: %+v", creates)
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
		{name: "cv_search", args: `{"query":"note","operations":["draft"]}`},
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
