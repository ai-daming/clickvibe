package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// shareDesk adds a project source snapshot to the archive mock desk so the
// real Intake round can verify archived repository evidence against the
// current snapshot through the production callback path (the IntakeHandler
// source endpoint served by this desk over the shared registry).
type shareDesk struct {
	*archiveMockDesk
	files map[string]string
}

func (d *shareDesk) IntakeSource(context.Context, string) (protocol.Source, error) {
	return &fakeShareSource{files: d.files}, nil
}

type fakeShareSource struct{ files map[string]string }

func (s *fakeShareSource) Files(context.Context, string) (string, error)  { return "", nil }
func (s *fakeShareSource) Search(context.Context, string) (string, error) { return "", nil }
func (s *fakeShareSource) Read(_ context.Context, path string, _ int) (string, error) {
	return s.files[path], nil
}

func (d *shareDesk) createdIssues() []protocol.Issue {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]protocol.Issue(nil), d.created...)
}

// The #946 contract driven through the production entries: real Connector
// rounds (Web Talk + StartDevelopment) into a real IntakeHandler with a
// scripted model CLI and a local archive/source backend. The archived
// original agreement falls out of the 21-message window before the Start
// click; the Start round must recover it with real scoped archive reads,
// verify the archived App.tsx read against the current snapshot, and create
// exactly one issue carrying the complete #946 contract (switching project
// or issue and copying the current address bar, another authorized
// recipient, refresh stays, illustrative example domain, App.tsx verified
// while unread subpages stay unverified). The scripted model proves
// deterministic plumbing — prompt content, guards and write counts — not
// natural LLM generation.
func TestShareLongHistoryStartRecoversOriginalAgreementThroughProductionEntries(t *testing.T) {
	const (
		original = "分享诉求：复制地址栏 https://demo.example.com/ 就能直达对应的项目和工单页面，刷新后留在原页；切换项目或工单后直接复制当前地址栏也要直达对应页面；其他有权限的人打开链接同样直达；示例域名仅作说明"
		appPath  = "apps/web-console/src/App.tsx"
		appTSX   = "export default function App() {\n  const params = new URLSearchParams(window.location.search);\n  return <ShareRoute project={params.get('project')} issue={params.get('issue')} />;\n}"
	)
	title := "分享链接直达对应项目和工单页面"
	createBody := "## Problem & Evidence\n" +
		"- 分享诉求来自归档原话：复制地址栏直达对应的项目和工单页面，刷新后留在原页；切换项目或工单后直接复制当前地址栏也要直达对应页面；其他有权限的人打开链接同样直达\n" +
		"- 示例域名 https://demo.example.com/ 仅用于说明，不作为硬编码约束\n" +
		"- 已核实：" + appPath + " 的路由读取方式（归档 cv_read 工具结果与当前项目快照一致）\n" +
		"- 未核实：分享页子组件边界尚未读取当前源码，按未知处理\n\n" +
		"## Goal\n" +
		"- 打开分享链接直达对应项目和工单页面，同址刷新仍留在原页\n" +
		"- 切换项目或工单后直接复制当前地址栏同样直达；其他有权限成员同样直达\n\n" +
		"## Non-goals\n" +
		"- 示例域名不升级为硬编码约束\n" +
		"- 子页边界核实前不写成已确认事实\n\n" +
		"## Architecture & Technical Constraints\n" +
		"- **Architecture impact**: Web 前端路由读取（已核实 " + appPath + "）\n" +
		"- **Invariants**: 路由解析以 URL 为入口，不引入固定域名\n\n" +
		"## Acceptance Criteria\n" +
		"- [ ] 直接打开分享链接直达对应项目和工单页面\n" +
		"- [ ] 目标页面内刷新仍留在原页面\n" +
		"- [ ] 切换项目或工单后直接复制当前地址栏，打开后直达对应页面\n" +
		"- [ ] 其他有权限的成员打开同一链接同样直达，刷新后留在原页面\n" +
		"- [ ] 示例域名不升级为硬编码约束；子页边界核实前标为未确认\n" +
		"- [ ] 子页边界未核实时页面行为不回退到已核实路由之外\n\n" +
		"## Verification\n" +
		"- 复制地址栏直达、同址刷新、切换项目或工单后复制当前地址栏、其他有权限成员打开链接，均观察直达与留页\n\n" +
		"## Dependencies\nNone"
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "cv_create_issue", "arguments": map[string]any{"title": title, "body": createBody}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The dump path and payload are baked into the script: the model process
	// runs in the intake's working directory with no inherited TMPDIR, so an
	// absolute test-isolated path is baked in; overlapping runs never share
	// or delete each other's capture.
	dump := filepath.Join(t.TempDir(), "prompt.log")
	script := writeScript(t, "share.sh", fmt.Sprintf(`prompt=$(cat)
printf '%%s\n%%s\n' "=====ROUND=====" "$prompt" >> %q
case "$prompt" in
  *"## Current Operation"*)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_prepare_issue","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data %q "$CLICKVIBE_MCP" >/dev/null || exit 23
    printf '已创建工单。'
    ;;
  *"入口标题"*)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ready","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 24
    printf '入口标题可以先用项目名，范围不变。'
    ;;
  *"分享诉求"*)
    curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_read","arguments":{"path":"apps/web-console/src/App.tsx"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 25
    printf '已核实 App.tsx 的路由读取方式。'
    ;;
  *)
    printf '范围不变，继续。'
    ;;
esac`, dump, string(payload)))

	desk := &shareDesk{archiveMockDesk: newArchiveMockDesk(), files: map[string]string{appPath: appTSX}}
	cfg := archiveTestConfig(t, t.TempDir(), nil)
	cfg.Feishu = FeishuConfig{}
	cfg.setModel(t, []string{script, "-p"})
	h := newArchiveHandler(t, desk, cfg)
	e := h.eng

	// The reported entry is the Web console: every round goes through the
	// real authenticated HTTP routes, not direct engine calls.
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := newClient(t, srv)
	talk := func(body map[string]any) Turn {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		res, raw := c.do("POST", "/api/conversations/talk", "application/json", string(b), "alice")
		if res.StatusCode != 200 {
			t.Fatalf("talk %d: %s", res.StatusCode, raw)
		}
		var turn Turn
		if err := json.Unmarshal(raw, &turn); err != nil {
			t.Fatalf("talk turn: %s %v", raw, err)
		}
		return turn
	}
	first := talk(map[string]any{"project": "demo", "text": original})
	convID := first.ConversationID
	if convID == "" {
		t.Fatal("talk must open a conversation")
	}
	// Filler rounds push the original agreement out of the 21-message
	// window; every round archives its messages through the real outbox.
	for i := 2; i <= 12; i++ {
		talk(map[string]any{"project": "demo", "conversation_id": convID,
			"text": "补充第" + string(rune('0'+i%10)) + "轮：继续讨论分享链接范围"})
	}
	// An ordinary follow-up question opens its own round and must not write.
	if len(desk.createdIssues()) != 0 {
		t.Fatalf("discussion rounds must not create: %+v", desk.createdIssues())
	}
	ready := talk(map[string]any{"project": "demo", "conversation_id": convID, "text": "入口标题用什么比较好？"})
	if !ready.ReadyToDevelop || ready.DevRound == "" {
		t.Fatalf("follow-up round should converge with a start token: %+v", ready)
	}
	// The saved conversation keeps the real speakers: the original agreement
	// stays a user message and assistant rounds never render as user.
	if res, raw := c.do("GET", "/api/conversations/"+convID, "", "", "alice"); res.StatusCode != 200 {
		t.Fatalf("conversation view: %d %s", res.StatusCode, raw)
	} else {
		var view ConvView
		if err := json.Unmarshal(raw, &view); err != nil {
			t.Fatalf("conversation view: %v", err)
		}
		sawOriginal, sawAssistant := false, false
		for _, m := range view.Messages {
			switch {
			case m.Text == original:
				sawOriginal = true
				if m.Role != "user" {
					t.Fatalf("original agreement saved with role %q, want user", m.Role)
				}
			case m.Role == "assistant":
				sawAssistant = true
			}
		}
		if !sawOriginal || !sawAssistant {
			t.Fatalf("conversation view missing original user message or any assistant round: %+v", view.Messages)
		}
	}

	// The Start click needs the archived original agreement already durable:
	// wait for the real archive flush of all 26 messages (13 rounds × 2).
	scope := func() protocol.IntakeScope {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.st.st.Convs[convID].archiveScope()
	}()
	ctx := context.Background()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rows, err := desk.IntakeRecords(ctx, protocol.IntakeArchiveFilter{Scope: scope, Kind: protocol.IntakeKindMessage})
		if err != nil {
			t.Fatalf("archive read: %v", err)
		}
		if len(rows) >= 26 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("archive never flushed all messages: %d", len(rows))
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.mu.Lock()
	live := len(e.st.st.Convs[convID].Messages)
	e.mu.Unlock()
	if live < 26 {
		t.Fatalf("fixture must carry more than the 21-message window: %d live messages", live)
	}

	// The ordinary follow-up before the click must not have written.
	if n := len(desk.createdIssues()); n != 0 {
		t.Fatalf("follow-up must not create before the click: %d issues", n)
	}
	startBody, _ := json.Marshal(map[string]any{"conversation_id": convID, "round": ready.DevRound})
	if res, raw := c.do("POST", "/api/conversations/start", "application/json", string(startBody), "alice"); res.StatusCode != 200 {
		t.Fatalf("start click: %d %s", res.StatusCode, raw)
	}
	// A replayed click on the same start entry stays idempotent: the reply
	// points at the existing issue and nothing new is written.
	if res, raw := c.do("POST", "/api/conversations/start", "application/json", string(startBody), "alice"); res.StatusCode != 200 || !strings.Contains(string(raw), "Issue #") {
		t.Fatalf("replayed click must point at the issue: %d %s", res.StatusCode, raw)
	}
	created := desk.createdIssues()
	if len(created) != 1 {
		t.Fatalf("start click must create exactly one issue even replayed: %+v", created)
	}
	if created[0].Title != title {
		t.Fatalf("created title = %q", created[0].Title)
	}
	for _, want := range []string{
		"复制地址栏直达对应的项目和工单页面",
		"切换项目或工单后直接复制当前地址栏",
		"其他有权限的人打开链接同样直达",
		"刷新后留在原页",
		"示例域名 https://demo.example.com/ 仅用于说明，不作为硬编码约束",
		"已核实：" + appPath,
		"未核实：分享页子组件边界",
	} {
		if !strings.Contains(created[0].Body, want) {
			t.Fatalf("created body missing %q:\n%s", want, created[0].Body)
		}
	}
	// The written body must follow the real issue-contract template: every
	// required Section 6 header from docs/issue-contract.md must appear, so
	// the scripted submission cannot bypass meaningful contract validation.
	contractRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "issue-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, header := range []string{"## Problem & Evidence", "## Goal", "## Non-goals",
		"## Architecture & Technical Constraints", "## Acceptance Criteria", "## Verification", "## Dependencies"} {
		if !strings.Contains(string(contractRaw), header) {
			t.Fatalf("fixture drift: contract template lost %q", header)
		}
		if !strings.Contains(created[0].Body, header) {
			t.Fatalf("created body not contract-compliant, missing %q:\n%s", header, created[0].Body)
		}
	}
	// A no-prerequisite body keeps the literal "None" dependency line.
	if !strings.Contains(created[0].Body, "## Dependencies\nNone") {
		t.Fatalf("no-prerequisite body must keep the standalone None dependency line:\n%s", created[0].Body)
	}

	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(raw)
	// The last captured round is the Start click; Recovery Notes and the
	// recovered evidence sections precede the Current Operation marker.
	seg := strings.LastIndex(prompt, "=====ROUND=====")
	if seg < 0 {
		t.Fatal("no model rounds captured")
	}
	start := prompt[seg:]
	startIdx := strings.Index(start, "## Current Operation")
	if startIdx < 0 {
		t.Fatalf("last round is not the start click: %s", clip(start, 2000))
	}
	// The original agreement fell out of the carried 21-message window; it
	// is present only because the round rebuilt it with real scoped archive
	// reads, and the notes must say so honestly.
	if !strings.Contains(start, "已回查") || !strings.Contains(start, "近期窗口之外") {
		t.Fatalf("start prompt must show bounded recovery of out-of-window messages:\n%s", clip(start, 4000))
	}
	for _, want := range []string{
		"## Recovery Notes",
		original, // recovered original agreement, out of the carried window
		"## Recovered Repository Evidence",
		"cv_read",
		"URLSearchParams(window.location.search)",
	} {
		if !strings.Contains(start, want) {
			t.Fatalf("start prompt missing %q (real scoped recovery failed):\n%s", want, clip(start, 4000))
		}
	}
	if !strings.Contains(start, "已核实，与当前项目快照一致") {
		t.Fatalf("archived App.tsx read must be verified against the current snapshot:\n%s", clip(start, 4000))
	}
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
