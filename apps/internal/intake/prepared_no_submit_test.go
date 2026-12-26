package intake

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const falseCreationReply = "已创建工单 created-1，目前没有开放工单与此需求重复，可以开始开发了。"

// The incident of #943: the model loads the contract with cv_prepare_issue,
// never calls cv_create_issue or cv_draft, and answers with a fabricated
// "issue created" text. The attempted preparation without an accepted
// proposal is captured tool state; the reply is deterministically replaced
// by a truthful no-issue message, with no reply classification involved.
func TestPrepareOnlyFalseCreationReplyIsBlocked(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t,
		[]issueTestTool{{name: "cv_prepare_issue", args: `{}`}}, falseCreationReply)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-false-create", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-false-create", Role: "user", Text: "建单开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if strings.Contains(resp.Question, "已创建工单") || strings.Contains(resp.Question, "created-1") {
		t.Fatalf("false creation claim must not reach the user: %+v", resp)
	}
	if resp.Question == "" || !strings.Contains(resp.Question, "没有创建") {
		t.Fatalf("reply must be replaced by an explicit truthful no-issue message: %+v", resp)
	}
	if resp.Draft != nil || resp.Conflict != "" || resp.Ready {
		t.Fatalf("blocked round must not carry draft, conflict or ready: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("blocked round must not write an issue: %+v", creates)
	}
}

// A rejected cv_create_issue is a failed submission, not a success: even
// when the model answers with the fake created text afterwards, the round
// carries no issue write and the user sees the truthful no-issue message.
func TestRejectedSubmissionFalseCreationReplyIsBlocked(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t,
		[]issueTestTool{
			{name: "cv_prepare_issue", args: `{}`},
			{name: "cv_create_issue", args: `{}`}, // missing title/body: rejected
		}, falseCreationReply)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-rejected-create", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-rejected-create", Role: "user", Text: "建单开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if strings.Contains(resp.Question, "已创建工单") || strings.Contains(resp.Question, "created-1") {
		t.Fatalf("false creation claim after a rejected submission must not reach the user: %+v", resp)
	}
	if resp.Question == "" || !strings.Contains(resp.Question, "没有创建") {
		t.Fatalf("reply must state that no issue was created: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("rejected submission round must not write an issue: %+v", creates)
	}
}

// A converged round that only prepared (or whose submission was rejected)
// and then claims creation keeps the Start entry but loses the fabricated
// text: the safe instruction names the next action instead.
func TestReadyWithRejectedSubmissionKeepsStartEntryWithSafeInstruction(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := issueTestToolScript(t,
		[]issueTestTool{
			{name: "cv_prepare_issue", args: `{}`},
			{name: "cv_create_issue", args: `{}`}, // rejected
			{name: "cv_ready", args: `{}`},
		}, falseCreationReply)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-ready-rejected", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-ready-rejected", Role: "user", Text: "范围清楚了，收敛并建单"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !resp.Ready {
		t.Fatalf("valid Start entry must be preserved: %+v", resp)
	}
	if strings.Contains(resp.Question, "已创建工单") || strings.Contains(resp.Question, "created-1") {
		t.Fatalf("false creation claim must not reach the user: %+v", resp)
	}
	if !strings.Contains(resp.Question, "没有创建") || !strings.Contains(resp.Question, "开始开发") {
		t.Fatalf("safe instruction must state no issue and the next action: %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("round must not write an issue: %+v", creates)
	}
}

// A failed cv_prepare_issue (no snapshot stored) followed by the fake
// success text is the same bypass shape: preparation was attempted this
// round, so the deterministic guard applies to it too.
func TestFailedPreparationFalseCreationReplyIsBlocked(t *testing.T) {
	// The fake model attempts cv_prepare_issue (the list endpoint fails, so
	// no snapshot is stored) and then answers with the fake created text.
	prepare := issueTestRPC(t, 1, "cv_prepare_issue", `{}`)
	m := &modelRunner{argv: []string{"/bin/sh", "-c", `prompt=$(cat)
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '` + prepare + `' "$CLICKVIBE_MCP" >/dev/null || exit 23
printf '%s' '` + falseCreationReply + `'`}, timeout: 10 * time.Second}
	actions := &chatActions{issues: &issueAccess{
		ctx:       context.Background(),
		project:   "demo",
		listItems: func(context.Context) ([]protocol.Item, error) { return nil, errors.New("issue list unavailable") },
	}}
	out, err := m.discuss(context.Background(), "prompt", "建单开始开发", nil, nil, actions, nil, nil)
	if err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if out.Question != preparedNoSubmitReply {
		t.Fatalf("failed preparation must still trigger the truthful no-issue reply: %+v", out)
	}
	if out.Ready || out.Title != "" {
		t.Fatalf("blocked round must not carry ready or draft: %+v", out)
	}
}

// A converged round without any preparation keeps its closing sentence and
// the Start entry: the guard keys on attempted preparation only.
func TestReadyWithoutPrepareKeepsReplyAndButton(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	const reply = "范围已经清楚，可以点「开始开发」。"
	script := issueTestToolScript(t,
		[]issueTestTool{{name: "cv_ready", args: `{}`}}, reply)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-ready-noprepare", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-ready-noprepare", Role: "user", Text: "范围清楚了，收敛一下"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !resp.Ready || resp.Question != reply {
		t.Fatalf("ready round without preparation must keep its reply and button, got %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("ready round must not write an issue: %+v", creates)
	}
}

// An ordinary clarification without preparation passes through untouched:
// no attempted preparation, no deterministic replacement.
func TestOrdinaryClarificationWithoutPrepareIsPreserved(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	const reply = "契约里要求先确认部署范围：是只覆盖生产环境，还是包括预发？确认后我再提交。"
	script := issueTestToolScript(t, nil, reply)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-clarify", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-clarify", Role: "user", Text: "准备一下建单材料"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Question != reply {
		t.Fatalf("ordinary clarification must be preserved, got %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("clarification round must not write an issue: %+v", creates)
	}
}

// Regression: the healthy free-text path — cv_prepare_issue followed by
// cv_create_issue with the proposer asking to start in words — still reaches
// the independent intent check and creates exactly one issue.
func TestPrepareThenFreeTextCreateStillWorks(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"Determine only whether\"*)\n")
	payload := issueTestRPC(t, 1, "cv_authorize_issue", `{}`)
	b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
		issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	b.WriteString("    printf '%s' '已确认开工意图。'\n    ;;\n  *)\n")
	for i, c := range []issueTestTool{
		{name: "cv_prepare_issue", args: `{}`},
		{name: "cv_create_issue", args: issueTestDraftJSON},
	} {
		p := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
			issueTestShellQuote(p) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString("    printf '%s' '已按要求提交建单。'\n    ;;\nesac\n")
	script := issueTestWriteScript(t, "model.sh", b.String())
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-free-create", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-free-create", Role: "user", Text: "建单开始开发"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	creates := backend.createLog()
	if len(creates) != 1 {
		t.Fatalf("free-text create calls = %d, want 1: resp=%+v", len(creates), resp)
	}
	if resp.Draft == nil || resp.Draft.RequestID != creates[0].RequestID {
		t.Fatalf("created candidate missing or mismatched: %+v", resp)
	}
}

// A bare runner check: without a prepared snapshot the guard never triggers,
// so ordinary text replies are untouched.
func TestNoPrepareRoundUnaffected(t *testing.T) {
	m := &modelRunner{argv: []string{"/bin/sh", "-c", `cat >/dev/null
printf '%s' '先讨论缓存策略。'`}, timeout: 10 * time.Second}
	out, err := m.discuss(context.Background(), "prompt", "看看缓存", nil, nil, &chatActions{}, nil, nil)
	if err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if out.Question != "先讨论缓存策略。" {
		t.Fatalf("plain reply without preparation must pass through: %+v", out)
	}
}
