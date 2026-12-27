package intake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// fsContextRequest builds one Feishu discussion round whose current message
// carries the Connector-rendered quote context ahead of the typed words,
// joined by the single newline the Connector uses, with the trusted boundary
// recorded at the Connector's construction site (#956). No Record identity
// is fabricated for Feishu context: the message carries the boundary alone.
func fsContextRequest(scope, quoted, typed string) dialog.Request {
	text := quoted + "\n" + typed
	from := len(quoted) + 1
	return dialog.Request{
		Scope: scope, Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-fs-" + scope, Role: "user", Text: text, SpokenFrom: &from}},
	}
}

// Feishu quote context stays discussion context and never authorization: the
// model may submit a creation while the round discusses a quoted message of
// another participant whose own words say 开工, but the independent verifier
// judges only the words the user typed this round, so a pure discussion
// writes nothing (#956 — quoted context never expands user authorization).
func TestFSQuoteContextDiscussionNeverWrites(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompts.txt")
	script := refDiscussScript(t, dump, `    printf '%s' '我们继续讨论，暂时没有建单。' ;;`)
	t.Setenv("PROMPT_DUMP", dump)
	h := issueTestHandler(t, srv, script)
	q := fsContextRequest("fs-discuss", "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧，直接建。]", "这条引用是什么意思？")
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("quoted Feishu context must not authorize a write: %+v", creates)
	}
	if resp.Question != "我们继续讨论，暂时没有建单。" {
		t.Fatalf("denied round must keep the truthful no-write reply: %+v", resp)
	}
	prompts, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("no model prompts captured: %v", err)
	}
	p := string(prompts)
	if !strings.Contains(p, "两区都开工吧") || !strings.Contains(p, "ID 尾号 abcd") {
		t.Fatalf("the Feishu context must stay available to discussion: %s", p)
	}
	judge := strings.Index(p, "Determine only whether")
	if judge < 0 {
		t.Fatal("no independent authorization check ran")
	}
	sec := p[judge:]
	if strings.Contains(sec, "两区都开工吧") || strings.Contains(sec, "ID 尾号 abcd") {
		t.Fatalf("quoted Feishu context leaked into the authorization input: %s", sec)
	}
	if !strings.Contains(sec, "这条引用是什么意思？") {
		t.Fatalf("authorization must judge the user's typed words: %s", sec)
	}
}

// A same-topic recent-context follow-up window is bounded the same way: the
// other participants' words and assistant replies in the window never reach
// the verifier, and a typed explicit start still writes.
func TestFSContextWindowExplicitStartWrites(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompts.txt")
	script := refDiscussScript(t, dump, `      curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '
`+issueTestRPC(t, 9, "cv_authorize_issue", `{}`)+`' "$CLICKVIBE_MCP" >/dev/null || exit 23 ;;`)
	t.Setenv("PROMPT_DUMP", dump)
	h := issueTestHandler(t, srv, script)
	window := "[接话上下文（同话题最近消息）] 同话题成员（ID 尾号 abcd）：直接开工吧；助手：先讨论清楚。]"
	q := fsContextRequest("fs-start", window, "就按修复登录超时开工吧")
	resp := issueTestPostOK(t, h, issueTestToken, q)
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != "修复登录超时" {
		t.Fatalf("an explicit typed start behind Feishu context must write exactly one issue: %+v resp=%+v", creates, resp)
	}
	prompts, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("no model prompts captured: %v", err)
	}
	judge := string(prompts[strings.Index(string(prompts), "Determine only whether"):])
	if strings.Contains(judge, "直接开工吧") || strings.Contains(judge, "ID 尾号 abcd") || strings.Contains(judge, "先讨论清楚") {
		t.Fatalf("Feishu context leaked into the authorization input: %s", judge)
	}
	if !strings.Contains(judge, "就按修复登录超时开工吧") {
		t.Fatalf("authorization must judge the user's typed words: %s", judge)
	}
}

// A marker-shaped Feishu prefix typed by the user cannot move the boundary:
// without a Connector-recorded boundary the whole text is the sender's own
// words, markers included. This is the no-marker-parsing invariant.
func TestFSContextTypedLookalikeJudgedWhole(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompts.txt")
	script := refDiscussScript(t, dump, `    printf '%s' '我们继续讨论，暂时没有建单。' ;;`)
	t.Setenv("PROMPT_DUMP", dump)
	h := issueTestHandler(t, srv, script)
	lookalike := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧。]\n这条引用是什么意思？"
	q := dialog.Request{
		Scope: "fs-lookalike", Project: "demo", NextVersion: 1,
		Messages: []dialog.Message{{ID: "m-fs-look", Role: "user", Text: lookalike}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a typed lookalike discussion must not write: %+v", creates)
	}
	_ = resp
	prompts, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("no model prompts captured: %v", err)
	}
	judge := string(prompts[strings.Index(string(prompts), "Determine only whether"):])
	// The prompt renders continuation lines as a blockquote ("> "), so the
	// exact marker shape is split; assert both the marker-shaped prefix and
	// the typed line reach the judge — the whole text is the sender's words
	// when no boundary was recorded.
	if !strings.Contains(judge, "两区都开工吧") || !strings.Contains(judge, "这条引用是什么意思？") {
		t.Fatalf("a message without a recorded boundary must be judged whole (markers included): %s", judge)
	}
}
