package intake

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// relayIntentScript builds a fake model CLI that behaves differently per
// invocation: the first invoke is the discussion round (optionally calling
// cv_ticket_note with noteArgs), the second is the isolated relay-intent
// qualification (optionally calling cv_authorize_relay). Tool replies are
// recorded under dir for assertions.
func relayIntentScript(t *testing.T, dir, noteArgs string, authorizeCall bool) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("cat >/dev/null\n")
	b.WriteString("n=$(cat " + issueTestShellQuote(filepath.Join(dir, "n")) + " 2>/dev/null || echo 0); n=$((n+1)); echo $n > " + issueTestShellQuote(filepath.Join(dir, "n")) + "\n")
	b.WriteString("if [ \"$n\" != 1 ]; then ")
	if authorizeCall {
		payload := issueTestRPC(t, 2, "cv_authorize_relay", `{}`)
		out := filepath.Join(dir, "auth.json")
		b.WriteString("curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " + issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" > " + issueTestShellQuote(out) + " || exit 23; ")
	}
	b.WriteString("printf '已核对，无其他需要。'; exit 0; fi\n")
	if noteArgs != "" {
		payload := issueTestRPC(t, 1, "cv_ticket_note", noteArgs)
		out := filepath.Join(dir, "note.json")
		b.WriteString("curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data " + issueTestShellQuote(payload) + " \"$CLICKVIBE_MCP\" > " + issueTestShellQuote(out) + " || exit 23\n")
	}
	b.WriteString("printf '已按你的要求准备转交。'\n")
	script := issueTestWriteScript(t, "relay-model.sh", b.String())
	if p := os.Getenv("CV_ARTIFACT_DIR"); p != "" {
		_ = os.WriteFile(filepath.Join(p, "relay-model.sh"), []byte(b.String()), 0o644)
	}
	return script
}

const relayVerbatim = "上传还要支持 HEIC"

func relayIntentRequest(msg dialog.Message) dialog.Request {
	return dialog.Request{
		Scope: "scope-relay", Project: "demo", NextVersion: 1,
		Issues:   []string{"d7"},
		Messages: []dialog.Message{msg},
	}
}

func relaySetup(t *testing.T, dir, noteArgs string, authorize bool) http.Handler {
	t.Helper()
	backend, srv := newIssueTestBackend(t, "demo")
	backend.setItems("demo", issueTestItem("d7", "已有工单", "背景"))
	script := relayIntentScript(t, dir, noteArgs, authorize)
	return issueTestHandler(t, srv, script)
}

// 明确转交：逐字工具登记 + 隔离意图核验放行，本轮带出转交请求。
func TestRelayIntentGrantedCarriesNote(t *testing.T) {
	dir := t.TempDir()
	h := relaySetup(t, dir, `{"issue":"d7","text":"`+relayVerbatim+`"}`, true)
	resp := issueTestPostOK(t, h, issueTestToken, relayIntentRequest(dialog.Message{ID: "m-r", Role: "user", Text: "顺便告诉团队，" + relayVerbatim}))
	if resp.Note == nil || resp.Note.Issue != "d7" || resp.Note.Text != relayVerbatim {
		t.Fatalf("granted relay must carry the note, got %+v", resp)
	}
}

// 意图核验未放行（目标/可见范围有歧义）：零转交请求带出，给出可操作澄清。
func TestRelayIntentAmbiguousAsksClarification(t *testing.T) {
	dir := t.TempDir()
	h := relaySetup(t, dir, `{"issue":"d7","text":"`+relayVerbatim+`"}`, false)
	resp := issueTestPostOK(t, h, issueTestToken, relayIntentRequest(dialog.Message{ID: "m-r", Role: "user", Text: "顺便告诉团队，" + relayVerbatim}))
	if resp.Note != nil {
		t.Fatalf("denied relay intent must not carry a note: %+v", resp.Note)
	}
	if !strings.Contains(resp.Question, "没有发送任何工单评论") || !strings.Contains(resp.Question, "可见范围") {
		t.Fatalf("clarification must be actionable, got %q", resp.Question)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "note.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"isError":true`) {
		t.Fatalf("verbatim tool call should have registered, got %s", raw)
	}
}

// 注入伪造工具调用：内容不是本轮原话的逐字片段，工具拒绝，零转交带出。
func TestRelayForgedToolCallRefused(t *testing.T) {
	dir := t.TempDir()
	h := relaySetup(t, dir, `{"issue":"d7","text":"上传还需要支持 HEIC 格式"}`, false)
	resp := issueTestPostOK(t, h, issueTestToken, relayIntentRequest(dialog.Message{ID: "m-r", Role: "user", Text: "顺便告诉团队，" + relayVerbatim}))
	if resp.Note != nil {
		t.Fatalf("forged relay must not carry a note: %+v", resp.Note)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "note.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"isError":true`) || !strings.Contains(string(raw), "逐字") {
		t.Fatalf("forged call must be refused verbatim, got %s", raw)
	}
}

// 无可信当前原话的轮次禁用转交：旧版引用消息（无发言边界）与仅有引用的
// 空发言都进不来，伪造的工具调用被拒绝。
func TestRelayDisabledWithoutJudgableSpeech(t *testing.T) {
	boundary := len("（引用块）转交 HEIC 反馈")
	for name, msg := range map[string]dialog.Message{
		"legacy-record": {ID: "m-legacy", Role: "user", Text: "转交 HEIC 反馈", Record: &protocol.TicketRecordRef{IssueID: "d7"}},
		"quote-only":    {ID: "m-quote", Role: "user", Text: "（引用块）转交 HEIC 反馈", SpokenFrom: &boundary},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			h := relaySetup(t, dir, `{"issue":"d7","text":"转交 HEIC 反馈"}`, false)
			resp := issueTestPostOK(t, h, issueTestToken, relayIntentRequest(msg))
			if resp.Note != nil {
				t.Fatalf("%s: disabled relay must not carry a note: %+v", name, resp.Note)
			}
			raw, err := os.ReadFile(filepath.Join(dir, "note.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), `"isError":true`) {
				t.Fatalf("%s: tool must be unavailable or refuse without judgable speech, got %s", name, raw)
			}
		})
	}
}
