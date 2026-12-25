package intake

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// prepareOnlyBranchScript builds a fake model CLI that runs the listed tool
// calls and replies with discussionReply during the main discussion round,
// and behaves differently when a follow-up verifier invocation asks whether
// the reply claims creation: guardCalls lists the verifier tool calls, and
// guardReply is the verifier's plain-text answer when guardCalls is empty.
// failGuard makes the verifier invocation exit non-zero instead of answering.
func prepareOnlyBranchScript(t *testing.T, calls []issueTestTool, discussionReply string, guardCalls []issueTestTool, guardReply string, failGuard bool) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("prompt=$(cat)\ncase \"$prompt\" in\n")
	b.WriteString("  *\"states or implies that an issue was already created\"*)\n")
	if failGuard {
		b.WriteString("    exit 23\n    ;;\n")
	} else {
		if len(guardCalls) == 0 {
			b.WriteString("    printf '%s' " + issueTestShellQuote(guardReply) + "\n    ;;\n")
		}
		for i, c := range guardCalls {
			payload := issueTestRPC(t, i+1, c.name, c.args)
			b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
				issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
		}
		if len(guardCalls) > 0 {
			b.WriteString("    printf '%s' " + issueTestShellQuote(guardReply) + "\n    ;;\n")
		}
	}
	b.WriteString("  *)\n")
	for i, c := range calls {
		payload := issueTestRPC(t, i+1, c.name, c.args)
		b.WriteString("    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " +
			issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" >/dev/null || exit 23\n")
	}
	b.WriteString("    printf '%s' " + issueTestShellQuote(discussionReply) + "\n    ;;\nesac\n")
	return issueTestWriteScript(t, "model.sh", b.String())
}

const falseCreationReply = "已创建工单 created-1，目前没有开放工单与此需求重复，可以开始开发了。"

// The incident of #943: the model loads the contract with cv_prepare_issue,
// never calls cv_create_issue or cv_draft, and answers with a fabricated
// "issue created" text. The prepared snapshot without any submission call is
// captured state; the reply must not reach the user as a success claim.
func TestPrepareOnlyFalseCreationReplyIsBlocked(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := prepareOnlyBranchScript(t,
		[]issueTestTool{{name: "cv_prepare_issue", args: `{}`}}, falseCreationReply,
		[]issueTestTool{{name: "cv_reply_claims_creation", args: `{}`}}, "已记录。", false)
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

// A prepared round whose reply is an honest clarification (the verifier does
// not see a creation claim) keeps the model's text: valid clarification is
// preserved even after cv_prepare_issue.
func TestPrepareOnlyClarificationReplyIsPreserved(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	const reply = "契约里要求先确认部署范围：是只覆盖生产环境，还是包括预发？确认后我再提交。"
	script := prepareOnlyBranchScript(t,
		[]issueTestTool{{name: "cv_prepare_issue", args: `{}`}}, reply,
		nil, "这条回复没有声称已建单。", false)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-clarify", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-clarify", Role: "user", Text: "准备一下建单材料"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if resp.Question != reply {
		t.Fatalf("honest clarification must be preserved, got %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("clarification round must not write an issue: %+v", creates)
	}
}

// When the guard itself cannot run, the round fails with a diagnostic
// instead of guessing: neither the model text nor a silent fallback ships.
func TestPrepareOnlyGuardFailureFailsTheRound(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	script := prepareOnlyBranchScript(t,
		[]issueTestTool{{name: "cv_prepare_issue", args: `{}`}}, falseCreationReply,
		nil, "", true)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-guard-fail", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-guard-fail", Role: "user", Text: "建单开始开发"}},
	}
	code, raw := issueTestPost(t, h, issueTestToken, q)
	if code != http.StatusBadGateway {
		t.Fatalf("guard failure must fail the round with 502, got %d body %s", code, raw)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("guard failure must not write an issue: %+v", creates)
	}
}

// A converged round that prepared but drafted nothing keeps its closing
// sentence and the Start entry: cv_ready rounds stay outside the guard.
func TestPrepareWithReadyKeepsReplyAndButton(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	const reply = "范围已经清楚，可以点「开始开发」。"
	script := prepareOnlyBranchScript(t,
		[]issueTestTool{{name: "cv_prepare_issue", args: `{}`}, {name: "cv_ready", args: `{}`}}, reply,
		nil, "不该被调用。", false)
	h := issueTestHandler(t, srv, script)
	q := dialog.Request{
		Scope: "scope-ready-prepare", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-ready-prepare", Role: "user", Text: "范围清楚了，收敛一下"}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if !resp.Ready || resp.Question != reply {
		t.Fatalf("ready round must keep its reply and button, got %+v", resp)
	}
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("ready round must not write an issue: %+v", creates)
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
	out, err := m.discuss(context.Background(), "prompt", "看看缓存", nil, nil, &chatActions{}, nil)
	if err != nil {
		t.Fatalf("discuss: %v", err)
	}
	if out.Question != "先讨论缓存策略。" {
		t.Fatalf("plain reply without preparation must pass through: %+v", out)
	}
}
