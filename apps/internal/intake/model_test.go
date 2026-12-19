package intake

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// writeScript drops an executable fake model CLI into the test directory.
func writeScript(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestModelDraftAndQuestion(t *testing.T) {
	m := &modelRunner{argv: draftScript(testDraftJSON), timeout: 10 * time.Second}
	out, err := m.run(context.Background(), "prompt")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Title != "修复登录超时" || out.Body == "" {
		t.Fatalf("unexpected output %+v", out)
	}

	question := writeScript(t, "q.sh", `cat >/dev/null
printf '%s' '目标仓库是哪一个？'
`)
	m = &modelRunner{argv: []string{question}, timeout: 10 * time.Second}
	out, err = m.run(context.Background(), "prompt")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out.Question != "目标仓库是哪一个？" || out.Title != "" {
		t.Fatalf("unexpected output %+v", out)
	}
}

func TestModelFailureRedacted(t *testing.T) {
	boom := writeScript(t, "boom.sh", `cat >/dev/null
echo 'token=supersecret line1
line2 with
more failure text' >&2
exit 1
`)
	m := &modelRunner{argv: []string{boom}, timeout: 10 * time.Second, secrets: []string{"supersecret"}}
	_, err := m.run(context.Background(), "prompt")
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Fatalf("cause must be single-line: %q", msg)
	}
	if strings.Contains(msg, "supersecret") {
		t.Fatalf("secret leaked: %q", msg)
	}
	if !strings.Contains(msg, "model") {
		t.Fatalf("cause must name the phase: %q", msg)
	}
	if len([]rune(msg)) > 400 {
		t.Fatalf("cause must be bounded: %d runes", len([]rune(msg)))
	}
}

func TestModelTimeout(t *testing.T) {
	slow := writeScript(t, "slow.sh", "sleep 5\n")
	m := &modelRunner{argv: []string{slow}, timeout: 300 * time.Millisecond}
	start := time.Now()
	_, err := m.run(context.Background(), "prompt")
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "超时") && !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("unexpected error: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("timeout not enforced: %v", time.Since(start))
	}
}

func TestModelPromptCarriesInstructions(t *testing.T) {
	if strings.TrimSpace(modelInstructions) == "" {
		t.Fatal("modelInstructions must not be empty")
	}
	for _, want := range []string{"关键", "提案", "创建", "cv_draft"} {
		if !strings.Contains(modelInstructions, want) {
			t.Fatalf("modelInstructions missing %q", want)
		}
	}
	// The prompt must inject the repo contract verbatim plus project
	// context, history and the user's current words, so confirmed scope and
	// user-specified constraints actually reach the model unchanged.
	items := []protocol.Item{{Issue: protocol.Issue{ID: "7", Title: "已有工单", Body: "既有需求正文"}, Status: "available"}}
	hist := []message{
		{Role: "user", Text: "上一轮确认过：只交付结果，不引入新依赖"},
		{Role: "assistant", Text: "已确认这个范围。"},
	}
	cur := "做导出功能；验证场景是导出文件可再次导入；未知事实标记 unknown"
	full := buildPrompt("demo 项目快照", items, hist, cur, nil, issueContract)
	for _, want := range []string{
		issueContract, "demo 项目快照", "已有工单", "既有需求正文",
		"上一轮确认过：只交付结果，不引入新依赖", "已确认这个范围", cur,
	} {
		if !strings.Contains(full, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
	prompt := buildPrompt("demo", nil, nil, "怎么做？", nil, "Issue contract")
	if json.Valid([]byte(prompt)) || !strings.Contains(prompt, modelInstructions) {
		t.Fatalf("expected plain instructions, got %s", prompt)
	}
}

func TestModelEnvFilteredAndTempWorkdir(t *testing.T) {
	t.Setenv("CV_INTAKE_TOKEN", "intake-secret")
	t.Setenv("GIT_ASKPASS", "git-secret")
	t.Setenv("SSH_AUTH_SOCK", "ssh-secret")
	t.Setenv("CV_SERVER_TOKEN", "server-secret")
	t.Setenv("CV_ADMIN_PASSWORD", "password")
	t.Setenv("GH_TOKEN", "gh-tok")
	t.Setenv("GITHUB_TOKEN", "github-tok")
	t.Setenv("GH_ENTERPRISE_TOKEN", "ghe-tok")
	t.Setenv("CLICKVIBE_FEED", "cv-feed")
	t.Setenv("FEISHU_APP_SECRET", "fs-secret")
	t.Setenv("HOME_MUST_STAY", "keep")
	script := writeScript(t, "env.sh", `cat >/dev/null
printf '%s|%s|%s' "$PWD" "$GH_TOKEN$CV_ADMIN_PASSWORD$CV_INTAKE_TOKEN$GIT_ASKPASS$SSH_AUTH_SOCK$GITHUB_TOKEN$GH_ENTERPRISE_TOKEN" "$FEISHU_APP_SECRET$CV_SERVER_TOKEN"
`)
	m := &modelRunner{argv: []string{script}, timeout: 10 * time.Second}
	out, err := m.run(context.Background(), "prompt")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	parts := strings.SplitN(out.Question, "|", 3)
	if len(parts) != 3 {
		t.Fatalf("unexpected output %q", out.Question)
	}
	wd, _ := os.Getwd()
	if parts[0] == wd || parts[0] == "" {
		t.Fatalf("expected a separate temp workdir, got %q", parts[0])
	}
	if parts[1] != "" || parts[2] != "" {
		t.Fatalf("model env leaked credentials: %q", out.Question)
	}
}

func TestModelFailureCarriesRedactedStderr(t *testing.T) {
	boom := writeScript(t, "boom2.sh", `cat >/dev/null
echo 'remote: Authorization: Bearer sk_live_abc refused' >&2
exit 1
`)
	m := &modelRunner{argv: []string{boom}, timeout: 10 * time.Second, secrets: []string{"sk_live_abc"}}
	_, err := m.run(context.Background(), "p")
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if strings.Contains(msg, "sk_live_abc") {
		t.Fatalf("secret leaked: %q", msg)
	}
	if !strings.Contains(msg, "refused") {
		t.Fatalf("stderr diagnostic missing, got only exit code: %q", msg)
	}
	if strings.Contains(msg, "\n") {
		t.Fatalf("cause must be single-line: %q", msg)
	}
}

func TestModelFencedJSONRemainsUnchanged(t *testing.T) {
	fenced := writeScript(t, "fenced.sh", "cat >/dev/null\nprintf '\x60\x60\x60json\\n{\"question\":\"分支？\"}\x60\x60\x60\\n'\n")
	m := &modelRunner{argv: []string{fenced}, timeout: 10 * time.Second}
	out, err := m.run(context.Background(), "p")
	if err != nil {
		t.Fatalf("fenced json rejected: %v", err)
	}
	if !strings.Contains(out.Question, "\x60\x60\x60json") || !strings.Contains(out.Question, "分支？") || out.Title != "" {
		t.Fatalf("unexpected output %+v", out)
	}
}

func TestRedactURLAndBearer(t *testing.T) {
	secrets := []string{"s3cret"}
	got := redact("git push failed token=abc password=sup3rsecret https://user:sup3r@host/x and Authorization: Bearer abc.def-ghi", secrets)
	for _, leak := range []string{"s3cret", "sup3rsecret", "token=abc", "password=sup3rsecret", "sup3r", "user:sup3r@host", "abc.def-ghi"} {
		if strings.Contains(got, leak) {
			t.Fatalf("leak %q in %q", leak, got)
		}
	}
	if !strings.Contains(got, "[已脱敏]") || strings.Contains(got, "\n") {
		t.Fatalf("bad redaction %q", got)
	}
}

func TestModelStdoutOverLimitRejected(t *testing.T) {
	flooder := writeScript(t, "flood.sh", `cat >/dev/null
head -c 1048577 /dev/zero | tr '\0' 'a'
`)
	m := &modelRunner{argv: []string{flooder}, timeout: 10 * time.Second}
	_, err := m.run(context.Background(), "p")
	if err == nil {
		t.Fatal("stdout over the limit must be rejected")
	}
	if !strings.Contains(err.Error(), "model") || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestChatCannotSubmitDraft(t *testing.T) {
	for _, reply := range []string{"可以，建单吧", testDraftJSON, "{not json"} {
		m := &modelRunner{argv: []string{"/bin/sh", "-c", `cat >/dev/null; printf '%s' "$1"`, "chat", reply}, timeout: 10 * time.Second}
		out, err := m.run(t.Context(), "prompt")
		if err != nil || out.Question != reply || out.Title != "" || out.Body != "" {
			t.Fatal(out, err)
		}
	}
}

// The chat can confirm or reuse its own pending draft; it is never offered
// an issue-action tool, because no chat message may operate an issue.
func TestChatToolsOfferOnlyTheDraft(t *testing.T) {
	c := &conversation{ID: "c1", Project: "demo", Drafts: []draft{{Version: 3, Title: "t", Body: "b"}}}
	nop := func(string, string, json.RawMessage) modeltools.Result { return modeltools.Reply("", nil) }
	a := &chatActions{pending: &c.Drafts[0]}
	h := a.tools(modeltools.Handler{Call: nop})
	names := map[string]bool{}
	for _, d := range h.Definitions {
		names[d.Name] = true
	}
	if !names["cv_use_draft"] || names["cv_issue_action"] || names["cv_authorize_action"] || names["cv_authorize_draft"] {
		t.Fatalf("chat tools must offer cv_use_draft only, got %v", names)
	}
	// Without a pending draft the chat offers no action tool at all, and a
	// cv_use_draft call is refused instead of acting.
	bare := &chatActions{}
	hb := bare.tools(modeltools.Handler{Call: nop})
	if len(hb.Definitions) != 0 {
		t.Fatalf("no pending draft must mean no extra tools, got %v", hb.Definitions)
	}
	res := hb.Call("1", "cv_use_draft", json.RawMessage(`{}`))
	if !res.IsError {
		t.Fatal("cv_use_draft without a draft must be refused")
	}
}

// Reproduction: a CLI that echoes the whole prompt (>4096 bytes) to stderr
// while still asking a question on stdout must succeed; stderr keeps only
// its bounded head and never becomes a false failure.
func TestModelLongStderrDoesNotFailValidOutput(t *testing.T) {
	m := &modelRunner{argv: []string{"/bin/sh", "-c", "cat >&2; printf '%s' '目标仓库？'"}, timeout: 10 * time.Second}
	big := strings.Repeat("提示词内容", 2000) // 8000 runes, well beyond the 4096-byte stderr cap
	out, err := m.run(context.Background(), big)
	if err != nil {
		t.Fatalf("long stderr must not fail a valid run: %v", err)
	}
	if out.Question != "目标仓库？" {
		t.Fatalf("unexpected output %+v", out)
	}
}
func TestBuildPromptCarriesInstructionsAndTwoRounds(t *testing.T) {
	atts := []Attachment{{Name: "shot", Ref: "repo://b/shot"}}
	conv := &conversation{ID: "c1", Project: "demo", Messages: []message{
		{Role: "user", Text: "第一轮描述", Attachments: []Attachment{{Name: "log", Ref: "repo://a/log"}}},
		{Role: "assistant", Text: "缺少信息\n请补充截图"},
		{Role: "user", Text: "第三轮消息", Attachments: atts},
	}}
	raw := buildPrompt(conv.Project, nil, conv.Messages[:len(conv.Messages)-1], "第三轮消息", atts, "contract-text")
	if !strings.HasPrefix(raw, modelInstructions) {
		t.Fatalf("prompt must start with standing instructions")
	}
	if json.Valid([]byte(raw)) {
		t.Fatalf("prompt must be readable Markdown, got JSON: %s", raw)
	}
	for _, want := range []string{"contract-text", "demo", "repo://a/log", "第一轮描述", "缺少信息\n> 请补充截图", "第三轮消息", "repo://b/shot"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("prompt missing %q: %s", want, raw)
		}
	}
	for _, p := range [][2]string{{"用户：", "第一轮描述"}, {"助手：", "缺少信息"}, {"用户：", "第三轮消息"}} {
		if !strings.Contains(raw, p[0]+"\n> "+p[1]) {
			t.Fatalf("history must pair role with its own message: %s", raw)
		}
	}
	if strings.Contains(raw, "\n缺少信息") || strings.Contains(raw, "\n请补充截图") {
		t.Fatalf("history lines must not leak unquoted: %s", raw)
	}
	if strings.Count(raw, "第三轮消息") != 1 || strings.Count(raw, "repo://b/shot") != 1 {
		t.Fatalf("current message and attachment must appear exactly once: %s", raw)
	}
}

func TestBuildPromptContextBounds(t *testing.T) {
	conv := &conversation{ID: "c1", Project: "demo"}
	for i := 0; i < 25; i++ {
		conv.Messages = append(conv.Messages, message{Role: "user", Text: "历史消息-" + string(rune('a'+i))})
	}
	long := strings.Repeat("史", 2500) + "\n尾行"
	conv.Messages = append(conv.Messages, message{Role: "user", Text: long, Attachments: []Attachment{{Name: "f", Ref: "repo://f"}}})
	cur := strings.Repeat("当", 2500)
	conv.Messages = append(conv.Messages, message{Role: "user", Text: cur})
	items := []protocol.Item{
		{Issue: protocol.Issue{ID: "d1", Title: "已关闭工单", Body: "无关内容", Closed: true}},
		{Issue: protocol.Issue{ID: "d2", Title: "仍然开放", Body: strings.Repeat("x", 300) + "TAILTAIL", Labels: []string{"bug", "p0"}}},
		{Issue: protocol.Issue{ID: "d3", Title: "多行工单", Body: "第一行\n第二行"}},
	}
	raw := buildPrompt(conv.Project, items, conv.Messages[:len(conv.Messages)-1], cur, nil, "契约内容")
	if strings.Contains(raw, "历史消息-a") || strings.Contains(raw, "历史消息-f") || !strings.Contains(raw, "历史消息-g") {
		t.Fatalf("history must drop the 6 oldest of 26 turns: %s", raw)
	}
	// 共保留 20 条：19 条普通前缀加第 26 条长消息。
	if strings.Count(raw, "历史消息-") != 19 {
		t.Fatalf("history must keep exactly 20 turns: %s", raw)
	}
	if strings.Contains(raw, strings.Repeat("史", 2001)) || strings.Contains(raw, "尾行") {
		t.Fatalf("history must be clipped to 2000 runes with tail line gone: %s", raw)
	}
	if !strings.Contains(raw, strings.Repeat("史", 2000)+"…") || !strings.Contains(raw, "repo://f") {
		t.Fatalf("clipped history must keep ellipsis and attachment: %s", raw)
	}
	if strings.Count(raw, cur) != 1 {
		t.Fatalf("current message over 2000 runes must be kept whole and once: %s", raw)
	}
	if strings.Contains(raw, "d1") || strings.Contains(raw, "已关闭工单") {
		t.Fatalf("closed issues must be excluded: %s", raw)
	}
	for _, want := range []string{"d2", "仍然开放", "bug", "p0", strings.Repeat("x", 300) + "…", "契约内容", "d3", "多行工单", "\n> 第一行\n> 第二行"} {
		if !strings.Contains(raw, want) {
			t.Fatalf("prompt missing %q: %s", want, raw)
		}
	}
	if strings.Contains(raw, "TAILTAIL") || strings.Contains(raw, "\n第一行") {
		t.Fatalf("issue fields must be clipped and fully quoted: %s", raw)
	}
	// The builder stays a pre-create discussion prompt: bound development
	// conversations never reach the model, so there is no bound variant —
	// no dedicated issue section and no full body of any single issue.
	conv.IssueID = "d2"
	bound := buildPrompt(conv.Project, items, nil, cur, nil, "契约内容")
	if strings.Contains(bound, "关联 Issue") || strings.Contains(bound, "TAILTAIL") {
		t.Fatal("the prompt builder must not have a bound variant", bound)
	}

}

// draftReplyText must carry the full body and natural choices.
func TestDraftReplyTextFullBodyAndChoices(t *testing.T) {
	long := strings.Repeat("正", 1000)
	reply := draftReplyText(&DraftView{Version: 1, Title: "标题", Body: long})
	if !strings.Contains(reply, long) {
		t.Fatal("expected full body without clipping")
	}
	if !strings.Contains(reply, "可以继续讨论") || strings.Contains(reply, "确认 v1") {
		t.Fatalf("expected natural confirmation, got %q", reply)
	}
	dup := draftReplyText(&DraftView{Version: 2, Title: "标题", Body: "正文", Duplicates: []Duplicate{{ID: "d7", Title: "已有单"}}})
	if !strings.Contains(dup, "单独新建") || !strings.Contains(dup, "沿用已有工单") || strings.Contains(dup, "沿用 v2") || !strings.Contains(dup, "#d7") {
		t.Fatalf("expected reuse/new choices, got %q", dup)
	}
}

// Once the model run has ended the request set is final: a late tool call
// is refused inside the actions lock instead of mutating the round.
func TestChatActionsRejectLateRequests(t *testing.T) {
	c := &conversation{ID: "c1", Project: "demo", Drafts: []draft{{Version: 3, Title: "t", Body: "b"}}}
	nop := func(string, string, json.RawMessage) modeltools.Result { return modeltools.Reply("", nil) }
	a := &chatActions{pending: &c.Drafts[0]}
	h := a.tools(modeltools.Handler{Call: nop})
	a.mu.Lock()
	a.finished = true
	a.mu.Unlock()
	if res := h.Call("1", "cv_use_draft", json.RawMessage(`{}`)); !res.IsError {
		t.Fatal("a finished round must refuse further requests")
	}
}

func TestMaterialToolsStayInConversation(t *testing.T) {
	f := []Attachment{{ID: "file", Name: "data.bin", Size: 4}}
	readFile := func(Attachment) ([]byte, error) { return []byte{0, 1, 2, 3}, nil }
	var err error
	m := materialTurn{readFile: readFile, inputs: map[string]Attachment{f[0].ID: f[0]}, limit: 4}
	if !m.read(f[0].ID).IsError {
		t.Fatal("must not treat binary as text")
	}
	for _, args := range []string{`{"source_id":"../other"}`, `{"name":"../secret.md","content":"a"}`, `{"path":"/etc/hosts"}`, `{"name":"a.txt","content":"12345"}`} {
		if err = m.attach([]byte(args)); err == nil {
			t.Fatal("unexpected reply", args)
		}
	}
	original, _ := json.Marshal(map[string]string{"source_id": f[0].ID})
	for range 2 {
		if err = m.attach(original); err != nil {
			t.Fatal(err)
		}
	}
	if results := m.result(); len(results) != 1 || results[0].ID != f[0].ID {
		t.Fatal(results)
	}
	other := materialTurn{readFile: readFile, limit: 10}
	if !other.read(f[0].ID).IsError || other.attach(original) == nil {
		t.Fatal("another conversation could read or send the original")
	}
}

const testDraftJSON = `{"title":"修复登录超时","body":"## Problem & Evidence\n- unknown\n\n## Goal\n- 修复登录超时\n\n## Non-goals\n- 无\n\n## Acceptance Criteria\n- [ ] 登录不再超时\n\n## Dependencies\n- None\n\nArchitecture impact: none"}`

func draftScript(reply string) []string {
	if !strings.HasPrefix(reply, "{") {
		return []string{"/bin/sh", "-c", `cat >/dev/null; printf '%s' "$1"`, "question", reply}
	}
	return []string{"/bin/sh", "-c", `cat >/dev/null
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_draft","arguments":'"$1"'}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo 草稿已交给你确认。`, "draft", reply}
}

type conversation struct {
	ID, Project, IssueID string
	Messages             []message
	Drafts               []draft
}
