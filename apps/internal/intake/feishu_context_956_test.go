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
		Scope: scope, Project: "demo", NextVersion: 1, Feishu: true,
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

// A marker-shaped Feishu prefix typed by the user stays judgable whole: the
// fresh plain message carries the Connector-stamped zero boundary (its whole
// text is the sender's own words), markers included. This is the
// no-marker-parsing invariant — the boundary comes only from the Connector,
// never from the text's shape.
func TestFSContextTypedLookalikeJudgedWhole(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompts.txt")
	script := refDiscussScript(t, dump, `    printf '%s' '我们继续讨论，暂时没有建单。' ;;`)
	t.Setenv("PROMPT_DUMP", dump)
	h := issueTestHandler(t, srv, script)
	lookalike := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧。]\n这条引用是什么意思？"
	zero := 0
	q := dialog.Request{
		Scope: "fs-lookalike", Project: "demo", NextVersion: 1, Feishu: true,
		Messages: []dialog.Message{{ID: "m-fs-look", Role: "user", Text: lookalike, SpokenFrom: &zero}},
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

// A legacy persisted Feishu current message (no trusted boundary — the
// pre-#956 Connector baked the rendered context into Text) keeps its
// historical ambiguous text intact for discussion but yields no verifier
// input at all: nothing in it authorizes a write, and a start requires a
// fresh explicit message, which the fixed Connector stamps (#956 upgrade
// rule). The request mirrors the restored round the Connector fixture in
// connector/feishu_quote_boundary_956_test.go actually produces.
func TestFSLegacyMessageDiscussionOnlyZeroWrite(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompts.txt")
	script := refDiscussScript(t, dump, `    printf '%s' '我们继续讨论，暂时没有建单。' ;;`)
	t.Setenv("PROMPT_DUMP", dump)
	h := issueTestHandler(t, srv, script)
	legacy := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧，直接建。]\n这个引用是什么意思？"
	q := dialog.Request{
		Scope: "fs-legacy", Project: "demo", NextVersion: 1, Feishu: true,
		Messages: []dialog.Message{{ID: "m-fs-legacy", Role: "user", Text: legacy}},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	if creates := backend.createLog(); len(creates) != 0 {
		t.Fatalf("a legacy Feishu message must not authorize a write: %+v", creates)
	}
	if resp.Question != "我们继续讨论，暂时没有建单。" {
		t.Fatalf("denied round must keep the truthful no-write reply: %+v", resp)
	}
	prompts, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("no model prompts captured: %v", err)
	}
	p := string(prompts)
	// The ambiguous text stays available to discussion.
	if !strings.Contains(p, "两区都开工吧，直接建。") || !strings.Contains(p, "这个引用是什么意思？") {
		t.Fatalf("the legacy message must keep its historical text for discussion: %s", p)
	}
	if !strings.Contains(p, "重新发送一条明确的新消息") {
		t.Fatalf("the legacy notice must tell the sender to re-state explicitly: %s", p)
	}
	// No verifier input may be sourced from the legacy text: the empty
	// judgable words mean the independent authorization check never even
	// runs (authorized() refuses an empty utterance without a model call).
	if strings.Contains(p, "Determine only whether") {
		judge := p[strings.Index(p, "Determine only whether"):]
		if strings.Contains(judge, "两区都开工吧") || strings.Contains(judge, "这个引用是什么意思") {
			t.Fatalf("legacy Feishu text leaked into the authorization input: %s", judge)
		}
		t.Fatalf("a legacy Feishu round must not run the authorization check on its text: %s", judge)
	}
}

// The legacy history does not block a fresh explicit message: with the
// ambiguous legacy message only in history, the current round's fresh plain
// message — stamped with the zero boundary by the fixed Connector — is
// judged whole, markers included, and a real create goes through.
func TestFSLegacyHistoryDoesNotBlockFreshMessage(t *testing.T) {
	backend, srv := newIssueTestBackend(t, "demo")
	dump := filepath.Join(t.TempDir(), "prompts.txt")
	script := refDiscussScript(t, dump, `      curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '
`+issueTestRPC(t, 9, "cv_authorize_issue", `{}`)+`' "$CLICKVIBE_MCP" >/dev/null || exit 23 ;;`)
	t.Setenv("PROMPT_DUMP", dump)
	h := issueTestHandler(t, srv, script)
	legacy := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧，直接建。]\n这个引用是什么意思？"
	fresh := "[引用同话题成员（ID 尾号 abcd）之前的消息：两区都开工吧。]\n确认过需求了，就按修复登录超时开工吧"
	zero := 0
	q := dialog.Request{
		Scope: "fs-after-legacy", Project: "demo", NextVersion: 1, Feishu: true,
		Messages: []dialog.Message{
			{ID: "m-fs-hist", Role: "user", Text: legacy},
			{ID: "m-fs-fresh", Role: "user", Text: fresh, SpokenFrom: &zero},
		},
	}
	resp := issueTestPostOK(t, h, issueTestToken, q)
	creates := backend.createLog()
	if len(creates) != 1 || creates[0].Title != "修复登录超时" {
		t.Fatalf("a fresh stamped message after legacy history must write exactly one issue: %+v resp=%+v", creates, resp)
	}
	prompts, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("no model prompts captured: %v", err)
	}
	judge := string(prompts[strings.Index(string(prompts), "Determine only whether"):])
	if !strings.Contains(judge, "就按修复登录超时开工吧") {
		t.Fatalf("authorization must judge the fresh message's own words: %s", judge)
	}
	// The legacy message stays discussion background; it is not the round's
	// judged utterance (the trigger identity binds the fresh message).
	if !strings.Contains(string(prompts), "这个引用是什么意思？") {
		t.Fatalf("legacy history must stay available to discussion: %s", prompts)
	}
}
