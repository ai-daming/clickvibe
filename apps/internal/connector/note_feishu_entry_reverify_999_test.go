package connector

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// 复验 #999（候选 c0cc7353）：飞书群内自然语言转交，全部走正常事件入口
// （im.message.receive_v1 webhook → hub.process → 共享话题轮次），模型用
// 脚本化 CLI（真实 Intake 服务、真实工具链），并把脚本模型每轮实际看到
// 的完整 prompt 落盘，用来断言并说明模型可见上下文。

// feishuRelayScript is the scripted model CLI for the relay re-verify:
//   - the isolated relay-intent invoke (its prompt carries <<<RELAY)
//     grants the authorization;
//   - a main-discussion round whose prompt injects cv_ticket_note calls
//     the tool WITHOUT an issue argument: the single disclosed trusted
//     candidate is resolved by the system context, never extracted from
//     the prompt by the model, and the verbatim designated text is
//     relayed as-is;
//   - a round without personal associations (no cv_ticket_note) clarifies
//     and never sends;
//   - any other round answers as a plain reply.
//
// The full prompt of every invoke is copied to dump (a file under the
// test's own t.TempDir) for context assertions; the scratch file lives in
// the same controlled directory and is removed after use.
func feishuRelayScript(dump string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp "$(dirname "$1")/p.XXXXXX"); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"text":"上传还要支持 HEIC"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '已按你的要求准备转交。'
else
  printf '本次没有发送任何工单评论：目标工单或要逐字发送的内容不明确；如需转交请说明目标工单与逐字内容。'
rm -f "$P"
fi`, "relay", dump}
}

// feishuClarifyScript never sends: even with personal associations and the
// relay tool injected, a vague message must end as a clarification
// question, never a guessed public comment.
func feishuClarifyScript(dump string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp "$(dirname "$1")/p.XXXXXX"); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
rm -f "$P"
printf '本次没有发送任何工单评论：你想转交什么内容、发到哪个工单？请直接说明，确认后我再发送。'`, "clarify", dump}
}

// feishuWrongTargetScript relays with an explicit but wrong issue id
// (never associated, never disclosed): the tool must refuse and the round
// must end as a clarification with zero writes.
func feishuWrongTargetScript(dump string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp "$(dirname "$1")/p.XXXXXX"); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"issue":"demo-9","text":"上传还要支持 HEIC"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '本次没有发送任何工单评论：目标工单无效。'
else
  printf '本次没有发送任何工单评论。'
rm -f "$P"
fi`, "wrong", dump}
}

// feishuOmitTargetScript calls cv_ticket_note without an issue while the
// round has several trusted candidates: the tool must refuse (only a
// unique target may omit the number) and the round clarifies.
func feishuOmitTargetScript(dump string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp "$(dirname "$1")/p.XXXXXX"); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"text":"上传还要支持 HEIC"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '本次没有发送任何工单评论：目标工单不唯一，请指明要转交到哪个工单。'
else
  printf '本次没有发送任何工单评论。'
rm -f "$P"
fi`, "omit", dump}
}

// feishuNamedTargetScript relays to an explicitly named target among
// several trusted candidates; the verbatim content stays the user's words.
func feishuNamedTargetScript(dump, issue string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp "$(dirname "$1")/p.XXXXXX"); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"issue":"'"$2"'","text":"HEIC 反馈也给 demo-2"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '已按你的要求准备转交。'
else
  printf '本次没有发送任何工单评论。'
rm -f "$P"
fi`, "named", dump, issue}
}

// feishuTargetScript relays to an explicit target id with the verbatim
// designated text — used for targets that are associated but not (yet)
// disclosed: the tool must refuse the private target by itself.
func feishuTargetScript(dump, issue string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp "$(dirname "$1")/p.XXXXXX"); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"issue":"'"$2"'","text":"上传还要支持 HEIC"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '本次没有发送任何工单评论：目标工单无效。'
else
  printf '本次没有发送任何工单评论。'
rm -f "$P"
fi`, "target", dump, issue}
}

// feishuDenyScript makes a real tool attempt with an explicit target, but
// the isolated relay-intent invoke declines (plain text, no
// cv_authorize_relay call): the round must end as the actionable
// clarification with zero writes — a captured request is never sent
// without the independent verification.
func feishuDenyScript(dump, issue string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp "$(dirname "$1")/p.XXXXXX"); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  printf '该消息没有明确要求把这段内容作为公开评论转交到该工单，可见范围不明确，不予授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"issue":"'"$2"'","text":"上传还要支持 HEIC"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '已按你的要求准备转交。'
else
  printf '本次没有发送任何工单评论。'
rm -f "$P"
fi`, "deny", dump, issue}
}

func dumpPath(t *testing.T) string {
	t.Helper()
	dir := os.TempDir() + "/relay999fail"
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, "prompt.txt")
}

func isIDByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
}

// roundCardRefsIssueFree asserts that every intake progress card ledger
// entry (fact "round:N") keeps the #954 round attribution (the persistent
// slot is the evidence) but never the disclosure mark: the intake card
// shows only fixed stage labels, so it is a quotable, internally
// attributed reference and never a disclosed binding fact (#999).
func roundCardRefsIssueFree(t *testing.T, h *feishuHub) {
	t.Helper()
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	for _, r := range h.eng.st.st.Refs {
		if r.Kind != fsRefCard || !strings.HasPrefix(r.Fact, "round:") {
			continue
		}
		if r.Issue == "" {
			t.Fatalf("intake progress card ref must keep its round attribution: %+v", r)
		}
		if r.Disclosed {
			t.Fatalf("intake progress card ref must never be a disclosed fact: %+v", r)
		}
	}
}

func readDump(t *testing.T, path string) string {
	t.Helper()
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read model prompt dump %s: %v", path, err)
	}
	return string(buf)
}

func deskUserComments(t *testing.T, desk *mockDesk, project, issue string) []protocol.Comment {
	t.Helper()
	cs, err := desk.Comments(t.Context(), project, issue)
	if err != nil {
		t.Fatalf("Comments: %v", err)
	}
	var out []protocol.Comment
	for _, c := range cs {
		if c.Role == "user" {
			out = append(out, c)
		}
	}
	return out
}

// 飞书群同一话题：建单绑定后依次「普通询价」「未报工单号的明确转交（目标和
// 公开范围从可信上下文确定）」「无关联成员试图转交（越权）」「目标/内容歧义
// 先澄清」。断言：询价零评论；转交只发指定 HEIC 内容且待办保留；无关联成员
// 的轮次不注入个人转交工具、零评论；歧义轮先澄清零评论；全程工单操作为零。
func TestFeishuGroupRelayEntryReverify999(t *testing.T) {
	dir := t.TempDir()
	ft := newFeishuTest(t, "", nil)
	// 真实飞书对每条回复回传唯一 message_id；替身默认恒定 om_reply 会在
	// 共享台账里互相覆盖助手回复，这里开启唯一 id 模式复现真实行为。
	ft.feishu.setUniqueReplyIDs(true)
	// 同一群话题 om_r1：首条消息的 root 是它自己的 id，后续消息都挂在
	// 同一 root 下，才落进同一个共享话题会话。
	send := func(id, text string) string {
		t.Helper()
		if s, _ := ft.postEvent(fsMsgBody("evt-"+id, id, "om_r1", "oc_rv", "group", "user", fsOIDA, text)); s != 200 {
			t.Fatalf("event %s: %d", id, s)
		}
		req := ft.feishu.waitReply(t)
		return req.text
	}
	// 建单绑定：草案轮 + cv_use_draft 确认轮（与既有群话题用例同路径）。
	ft.eng.cfg.setModel(t, draftScript(testDraftJSON))
	if got := send("om_r1", "登录超时需要修复"); !strings.Contains(got, "【草稿 v1】") {
		t.Fatalf("draft reply: %q", got)
	}
	ft.eng.cfg.setModel(t, toolCLI(t, "cv_use_draft", "{}", true))
	got := send("om_r2", "就按刚才这个做吧")
	if !strings.Contains(got, "已创建 Issue") {
		t.Fatalf("confirm reply: %q created=%+v acts=%+v comments=%+v", got, ft.desk.created, ft.desk.acts, ft.desk.comments)
	}
	if len(ft.desk.created) != 1 {
		t.Fatalf("created %+v", ft.desk.created)
	}
	issue := ft.desk.created[0].ID
	// 既有明确待办：工单等待方案 A/B 的提问与选项评论。
	todo := relayTodoSeed(t, ft.desk, "demo", issue)
	assertTodo := func(comments int) {
		t.Helper()
		relayTodo(t, ft.desk, "demo", issue, todo, comments)
		if len(ft.desk.acts) != 0 {
			t.Fatalf("round produced desk acts: %+v", ft.desk.acts)
		}
	}

	// 1) 普通询价：零评论、待办保留。
	ft.eng.cfg.setModel(t, draftScript("该工单进行中，等你确认选方案 A 还是方案 B。"))
	if got := send("om_r3", "这个工单现在什么状态？"); !strings.Contains(got, "方案 A") {
		t.Fatalf("inquiry reply: %q", got)
	}
	if cs := deskUserComments(t, ft.desk, "demo", issue); len(cs) != 0 {
		t.Fatalf("inquiry wrote %d user comments: %+v", len(cs), cs)
	}
	assertTodo(1)

	// 2) 未报工单号的明确转交：目标与公开范围从可信上下文（本轮已关联
	// 工单 + 用户原话）确定，只发送指定 HEIC 内容，待办保留。
	dumpRelay := dir + "/prompt-alice-relay.txt"
	ft.eng.cfg.setModel(t, feishuRelayScript(dumpRelay))
	gotRelay := send("om_r4", "顺便告诉团队，上传还要支持 HEIC")
	if !strings.Contains(gotRelay, "转交") {
		if buf, err := os.ReadFile(dumpRelay); err == nil {
			s := string(buf)
			t.Fatalf("relay reply: %q assoc=%v receipt=%v draft=%v promptLen=%d", gotRelay, strings.Contains(s, "已关联以下工单"), strings.Contains(s, "已创建 Issue"), strings.Contains(s, "草稿 v1"), len(s))
		}
		t.Fatalf("relay reply: %q (no prompt dump)", gotRelay)
	}
	cs := deskUserComments(t, ft.desk, "demo", issue)
	if len(cs) != 1 {
		if buf, err := os.ReadFile(dumpRelay); err == nil {
			s := string(buf)
			t.Fatalf("relay wrote %d user comments: %+v assoc=%v receipt=%v toolenv=see prompt len=%d tail: %.400s", len(cs), cs, strings.Contains(s, "已关联以下工单"), strings.Contains(s, "已创建 Issue"), len(s), s[max(0, len(s)-400):])
		}
		t.Fatalf("relay wrote %d user comments: %+v (no dump)", len(cs), cs)
	}
	if cs[0].Text != "上传还要支持 HEIC" || !strings.HasPrefix(cs[0].RequestID, noteRequestIDPrefix) {
		t.Fatalf("relay comment wrong: %+v", cs[0])
	}
	if cs[0].QuestionID != "" || cs[0].ExpectedWaitID != nil || len(cs[0].Options) > 0 {
		t.Fatalf("relay comment carries todo credentials: %+v", cs[0])
	}
	assertTodo(2)
	// 既有正例保留：实际成功的建单回执是披露事实的来源；同时仅内部关
	// 联的进展卡片（intakeCard 只渲染固定阶段标签）不能成为披露事实——
	// 台账中所有 round:N 卡片引用都不带工单归属，而披露集合恰为该工单
	// 且来自确认送达的助手回执。
	roundCardRefsIssueFree(t, ft.hub)
	ft.eng.mu.Lock()
	var receiptSource int
	for _, r := range ft.eng.st.st.Refs {
		if r.Issue == issue && r.Kind == fsRefAssistant {
			receiptSource++
		}
	}
	ft.eng.mu.Unlock()
	if receiptSource == 0 {
		t.Fatalf("the confirmed create receipt must be the disclosed-binding fact")
	}

	// 3) 无关联成员（ou_b）同话题试图转交：共享话题记忆可见，但个人
	// 转交工具不注入（原发送者权限），模型只能澄清，零评论。
	dumpBob := dir + "/prompt-bob-relay.txt"
	ft.eng.cfg.setModel(t, feishuRelayScript(dumpBob))
	if s, _ := ft.postEvent(fsMsgBody("evt-om_r5", "om_r5", "om_r1", "oc_rv", "group", "user", fsOIDB, "顺便告诉团队，上传还要支持 HEIC")); s != 200 {
		t.Fatalf("bob event: %d", s)
	}
	if got := ft.feishu.waitReply(t).text; !strings.Contains(got, "没有发送") {
		t.Fatalf("unassociated member reply must clarify, got %q", got)
	}
	if cs := deskUserComments(t, ft.desk, "demo", issue); len(cs) != 1 {
		t.Fatalf("unassociated member relay wrote %d extra comments: %+v", len(cs)-1, cs)
	}
	assertTodo(2)

	// 4) 目标/内容歧义：即使工具可用，含糊消息只澄清、不猜测发送。
	dumpAmb := dir + "/prompt-alice-ambiguous.txt"
	ft.eng.cfg.setModel(t, feishuClarifyScript(dumpAmb))
	if got := send("om_r6", "顺便告诉团队一下"); !strings.Contains(got, "没有发送") {
		t.Fatalf("ambiguous reply: %q", got)
	}
	if cs := deskUserComments(t, ft.desk, "demo", issue); len(cs) != 1 {
		t.Fatalf("ambiguous round wrote extra comments: %+v", cs)
	}
	assertTodo(2)

	// 5) 未公开私有绑定 + 群消息提到同/相似编号：demo-2 只私有关联到本
	// 会话（无任何话题内系统回执或卡片），成员消息文字提到 demo-2 也不
	// 能把它变成公开绑定；换一个明确但无效的编号同样被拒。
	ft.eng.mu.Lock()
	c := ft.eng.st.st.Convs["c1"]
	if c == nil {
		ft.eng.mu.Unlock()
		t.Fatalf("conversation c1 missing")
	}
	c.Issues = append(c.Issues, issueLink{ID: "demo-2", At: time.Now()})
	saveErr := ft.eng.st.save()
	bot, proj, chat, root := c.Bot, c.Project, c.Chat, c.Root
	ft.eng.mu.Unlock()
	if saveErr != nil {
		t.Fatalf("bind private association: %v", saveErr)
	}
	disclosedIDs := func() []string {
		ft.eng.mu.Lock()
		defer ft.eng.mu.Unlock()
		return ft.eng.feishuSharedIssueIDsLocked(bot, proj, chat, root)
	}
	dumpPrivate := dir + "/prompt-alice-private.txt"
	ft.eng.cfg.setModel(t, feishuWrongTargetScript(dumpPrivate))
	if got := send("om_r7", "顺便告诉团队，demo-2 和相似的 demo-11 也要支持 HEIC，转交给 demo-2"); !strings.Contains(got, "没有发送") {
		t.Fatalf("private-target relay must clarify, got %q", got)
	}
	if cs := deskUserComments(t, ft.desk, "demo", issue); len(cs) != 1 {
		t.Fatalf("private-target round wrote comments: %+v", cs)
	}
	if ids := disclosedIDs(); len(ids) != 1 || ids[0] != issue {
		t.Fatalf("chat text must never create a disclosed binding, got %v", ids)
	}
	if cs, err := ft.desk.Comments(t.Context(), "demo", "demo-2"); err != nil || len(cs) > 0 {
		t.Fatalf("demo-2 comments: %+v err=%v", cs, err)
	}
	assertTodo(2)
	privatePrompt := readDump(t, dumpPrivate)
	if !strings.Contains(privatePrompt, "已关联以下工单（ID 由系统提供，模型不能增删或扩大关联）：#"+issue) ||
		strings.Contains(privatePrompt, "#demo-2。") {
		t.Fatalf("private association must stay out of the shared association section")
	}
	// 5b) 尝试私有目标：demo-2 确实关联到本成员，但从未在话题内公开——
	// 即便明确指定 demo-2，工具也必须拒绝，不能依赖任何模型判断。
	dumpPriv2 := dir + "/prompt-alice-private-demo2.txt"
	ft.eng.cfg.setModel(t, feishuTargetScript(dumpPriv2, "demo-2"))
	if got := send("om_r7b", "顺便告诉团队，上传还要支持 HEIC，转交给 demo-2"); !strings.Contains(got, "没有发送") {
		t.Fatalf("private but associated target must be refused by the tool, got %q", got)
	}
	if cs := deskUserComments(t, ft.desk, "demo", issue); len(cs) != 1 {
		t.Fatalf("private-target attempt wrote comments: %+v", cs)
	}
	if cs, err := ft.desk.Comments(t.Context(), "demo", "demo-2"); err != nil || len(cs) > 0 {
		t.Fatalf("demo-2 must stay comment-free: %+v err=%v", cs, err)
	}
	assertTodo(2)

	// 6) 多个可信候选：Connector 给 demo-2 记入话题内已确认送达的卡片
	// 台账后，可信目标变为两个；省略编号必须澄清，不猜测发送。
	ft.eng.mu.Lock()
	c2 := ft.eng.st.st.Convs["c1"]
	job := fsJob{AppID: c2.Bot, Project: c2.Project, Chat: c2.Chat, Root: c2.Root, User: c2.User, Who: c2.User, Kind: fsChatGrp}
	ft.eng.mu.Unlock()
	// 模拟 Connector 已确认送达并展示编号的 demo-2 进展卡片（既有失败
	// fixture 方式的台账注入，Disclosed 语义与真实确认发送一致）。
	demo2Ref := fsCardRef(job, "om_card_demo2", "demo-2", "progress")
	demo2Ref.Disclosed = true
	if err := ft.hub.recordFSRef(demo2Ref); err != nil {
		t.Fatalf("record demo-2 card ref: %v", err)
	}
	if ids := disclosedIDs(); len(ids) != 2 {
		t.Fatalf("disclosed bindings after confirmed card, got %v", ids)
	}
	// 6a) 模型错选另一个可信目标：demo-2 现在也是公开可信候选，但原话
	// 只泛指「团队」，未指名 demo-2——工具可登记，隔离意图核验必须拒绝，
	// 零写入，不能凭「可信」就发送。
	dumpMis := dir + "/prompt-alice-mistrusted.txt"
	ft.eng.cfg.setModel(t, feishuDenyScript(dumpMis, "demo-2"))
	if got := send("om_r8a", "顺便告诉团队，上传还要支持 HEIC"); !strings.Contains(got, "没有发送") {
		t.Fatalf("mis-selected trusted target must end in clarification, got %q", got)
	}
	if cs := deskUserComments(t, ft.desk, "demo", issue); len(cs) != 1 {
		t.Fatalf("mis-selected round wrote comments to %s: %+v", issue, cs)
	}
	if cs, err := ft.desk.Comments(t.Context(), "demo", "demo-2"); err != nil || len(cs) > 0 {
		t.Fatalf("demo-2 must stay comment-free after mis-selection: %+v err=%v", cs, err)
	}
	assertTodo(2)
	misPrompt := readDump(t, dumpMis)
	if !strings.Contains(misPrompt, "System-provided trusted target set: #"+issue+"、#demo-2") {
		t.Fatalf("mis-selected round invoke must carry the full disclosed candidate set")
	}
	// 6b) 群内公开多个目标而个人只关联一个：撤销 demo-2 的个人关联后，
	// 本成员的可写集合只剩 demo-1，但公开集合仍是两个——缺编号是真实
	// 歧义，权限过滤不得自动消解为 demo-1，仍必须澄清。
	ft.eng.mu.Lock()
	c3 := ft.eng.st.st.Convs["c1"]
	kept := c3.Issues[:0]
	for _, l := range c3.Issues {
		if l.ID != "demo-2" {
			kept = append(kept, l)
		}
	}
	c3.Issues = kept
	saveErr2 := ft.eng.st.save()
	ft.eng.mu.Unlock()
	if saveErr2 != nil {
		t.Fatalf("drop private demo-2 association: %v", saveErr2)
	}
	dumpOmit := dir + "/prompt-alice-omit.txt"
	ft.eng.cfg.setModel(t, feishuOmitTargetScript(dumpOmit))
	if got := send("om_r8", "顺便告诉团队，上传还要支持 HEIC"); !strings.Contains(got, "没有发送") {
		t.Fatalf("multi-candidate omit-number relay must clarify, got %q", got)
	}
	if cs := deskUserComments(t, ft.desk, "demo", issue); len(cs) != 1 {
		t.Fatalf("omit round wrote comments: %+v", cs)
	}
	if cs, err := ft.desk.Comments(t.Context(), "demo", "demo-2"); err != nil || len(cs) > 0 {
		t.Fatalf("omit round must never resolve to the only associated issue: %+v err=%v", cs, err)
	}
	assertTodo(2)

	// 6c) 可见范围歧义进入隔离核验且零写入：真实尝试调用工具（显式指定
	// 唯一目标、逐字内容），但原话没有明确的公开转交指令——隔离核验拒绝，
	// 已登记的请求一条评论都不发。
	dumpScope := dir + "/prompt-alice-scope-ambiguous.txt"
	ft.eng.cfg.setModel(t, feishuDenyScript(dumpScope, issue))
	if got := send("om_r8c", "上传还要支持 HEIC，先记着就行"); !strings.Contains(got, "没有发送") {
		t.Fatalf("scope-ambiguous relay attempt must end in clarification, got %q", got)
	}
	if cs := deskUserComments(t, ft.desk, "demo", issue); len(cs) != 1 {
		t.Fatalf("scope-ambiguous round wrote comments: %+v", cs)
	}
	assertTodo(2)

	// 7) 多候选下明确指定可信目标：只发送指定内容到指定工单，另一工单
	// 零写入，待办保留。
	dumpNamed := dir + "/prompt-alice-named.txt"
	ft.eng.cfg.setModel(t, feishuNamedTargetScript(dumpNamed, issue))
	if got := send("om_r9", "把「HEIC 反馈也给 demo-2」转交给 "+issue+"，作为公开评论发给团队"); !strings.Contains(got, "转交") {
		t.Fatalf("named-target relay reply: %q", got)
	}
	cs = deskUserComments(t, ft.desk, "demo", issue)
	if len(cs) != 2 || cs[1].Text != "HEIC 反馈也给 demo-2" {
		t.Fatalf("named relay comments: %+v", cs)
	}
	if cs2, err := ft.desk.Comments(t.Context(), "demo", "demo-2"); err != nil || len(cs2) > 0 {
		t.Fatalf("demo-2 must stay comment-free: %+v err=%v", cs2, err)
	}
	assertTodo(3)
	// 隔离意图核验的 invoke 必须携带系统提供的可信候选集，且多候选时
	// 明确要求原话指名目标。
	namedPrompt := readDump(t, dumpNamed)
	if !strings.Contains(namedPrompt, "System-provided trusted target set: #"+issue+"、#demo-2") ||
		!strings.Contains(namedPrompt, "the message must name this exact target explicitly") {
		t.Fatalf("multi-candidate relay invoke must carry the candidate set and the naming requirement")
	}

	// 模型实际看到的上下文（脚本模型落盘的 prompt）：
	// 转交轮 —— 发言人边界、共享话题记忆（带发言人尾号）、个人关联工单、
	// 个人转交工具注入、触发原话；不出现任何原始 open_id。
	relayPrompt := readDump(t, dumpRelay)
	for _, want := range []string{
		"本条发言人：成员",
		"ID 尾号",
		"已关联以下工单（ID 由系统提供，模型不能增删或扩大关联）：#" + issue,
		"登录超时需要修复",
		"顺便告诉团队，上传还要支持 HEIC",
	} {
		if !strings.Contains(relayPrompt, want) {
			t.Fatalf("relay round prompt must show %q to the model", want)
		}
	}
	// 发言人只以稳定尾号出现：提示里允许的 "ou_…" 只能是不超过 4 字的
	// 尾号（fixture 用短 id 时尾号就是全 id），任何更长的原始 open id 都是泄漏。
	for i := 0; i+3 < len(relayPrompt); i++ {
		if relayPrompt[i:i+3] != "ou_" {
			continue
		}
		n := 0
		for j := i + 3; j < len(relayPrompt) && n < 5 && isIDByte(relayPrompt[j]); j++ {
			n++
		}
		if n >= 5 {
			t.Fatalf("model prompt must never carry a raw open id: %q", relayPrompt[i:min(i+20, len(relayPrompt))])
		}
	}
	// 越权成员轮 —— 有共享话题记忆与发言人边界，但没有个人关联工单，
	// 也没有个人转交工具：共享入口的个人工具接续以个人关联为界。
	bobPrompt := readDump(t, dumpBob)
	if !strings.Contains(bobPrompt, "本条发言人：成员") || !strings.Contains(bobPrompt, "登录超时需要修复") {
		t.Fatalf("shared topic memory must reach the unassociated member's round")
	}
	if strings.Contains(bobPrompt, "已关联以下工单") {
		t.Fatalf("unassociated member must not get personal associations or relay tool")
	}
	// 歧义轮 —— 含糊消息不构成转交授权（工具是否注入由关联工单决定，
	// 已由转交轮与越权轮的行为分别证明）。
	ambPrompt := readDump(t, dumpAmb)
	if !strings.Contains(ambPrompt, "顺便告诉团队一下") {
		t.Fatalf("ambiguous round prompt missing trigger words")
	}
}

// 开工展示让位路径（#954 既有失败/并发 fixture）的引用与披露语义：
// known-item 回执只经由话题通知（cardNotice）向话题展示「已建单 #ID」。
// 引用归属（#954）来自持久 slot 与已确认送达的原开工卡片，与通知无关；
// 通知是披露依据（#999）：确认送达后台账条目才 Disclosed（正例）；通知
// 丢失或未确认时引用保持归属但披露零值，SharedIssues 为空（负例）。
// 全部走真实卡片点击入口。
func TestStartYieldNoticeDisclosure999(t *testing.T) {
	old := fsProgressHoldWait
	fsProgressHoldWait = 150 * time.Millisecond
	defer func() { fsProgressHoldWait = old }()

	run := func(noticeFails bool) (refIssue string, sharedIDs []string, refs []fsRef) {
		fake := newCardFake()
		h, desk := newCardHub(t, fake, t.TempDir())
		h.eng.cfg.setModel(t, startReadyScript("范围已经清楚了。"))
		p, b := startCardFor954(t, h, fake, "om_root1", "m1", "修复登录超时")
		h.eng.cfg.setModel(t, startCreateScript(startDraftBody))

		gate := make(chan struct{})
		gateClosed := false
		closeGate := func() {
			desk.mu.Lock()
			desk.itemGate = nil
			desk.mu.Unlock()
			if !gateClosed {
				gateClosed = true
				close(gate)
			}
		}
		defer closeGate()
		desk.mu.Lock()
		desk.itemGate = gate
		desk.mu.Unlock()

		if resp := h.handleCardAction(cardEvent(t, "ev-y3", "cli_card", "oc_g", p.msgID, "ou_a", bindMap(t, b), nil)); !wantToast(resp, "success", "已受理") {
			t.Fatalf("proposer click must be accepted: %+v", resp)
		}
		for deadline := time.Now().Add(5 * time.Second); ; {
			if slot := progressSlotOf(t, h, "om_root1", "demo-1"); slot == p.msgID {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("slot never claimed: %q", progressSlotOf(t, h, "om_root1", "demo-1"))
			}
			time.Sleep(2 * time.Millisecond)
		}
		// 负例注入必须先于唯一一次进展 PATCH：话题通知发送失败，且同卡
		// 进展 PATCH 结果未明（503 unknown）——话题内没有任何一次确认展
		// 示过工单编号。
		fake.mu.Lock()
		sentBefore := fake.sent
		if noticeFails {
			fake.fail = true
			fake.patchFail = true
		}
		fake.mu.Unlock()
		progressDone := make(chan struct{})
		go func() {
			defer close(progressDone)
			desk.emitProgress("demo", "demo-1", protocol.ProgressSummary{Stage: "编码中"}, true)
		}()
		pr := waitChan(t, fake.patches)
		if pr.root != p.msgID || !strings.Contains(pr.cardRaw, "编码中") {
			t.Fatalf("expired wait must PATCH progress onto the clicked card: %+v", pr)
		}
		closeGate()
		if noticeFails {
			// The notice POST was injected to fail: nothing may appear in the
			// topic, so never wait for a reply here.
			fake.mu.Lock()
			failed := fake.fail
			fake.mu.Unlock()
			if !failed {
				t.Fatalf("notice failure injection lost")
			}
		} else {
			notice := waitChan(t, fake.replies)
			if !strings.Contains(notice, "已建单 #demo-1") {
				t.Fatalf("the yielded start result must name the issue: %q", notice)
			}
		}
		select {
		case <-progressDone:
		case <-time.After(5 * time.Second):
			t.Fatal("the delivered progress tick never finished")
		}
		// 卡片回调 goroutine 在派发前登记 h.inflight（cards.go），idle() 覆盖
		// 回调路径尾部的引用台账写入：在这里等待它真正完成，才能既保证负例
		// 的失败注入先于唯一一次通知尝试被观察到，又保证随后读取台账时
		// bindStartCardFSRef 已经落库（不能以 fake.replies/sent 这类平台请求
		// 回执替代处理完成的边界）。
		for deadline := time.Now().Add(5 * time.Second); !h.idle(); {
			if time.Now().After(deadline) {
				t.Fatalf("card callback never drained: %d in flight, %d queued",
					h.inflight.Load(), len(h.queue))
			}
			time.Sleep(2 * time.Millisecond)
		}
		if noticeFails {
			// The notice POST attempt (counted even when it fails) must be
			// observed before the injection is lifted.
			for deadline := time.Now().Add(5 * time.Second); ; {
				fake.mu.Lock()
				attempted := fake.sent > sentBefore
				fake.mu.Unlock()
				if attempted {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the notice POST was never attempted")
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
		fake.mu.Lock()
		fake.fail = false
		fake.patchFail = false
		fake.mu.Unlock()
		h.eng.mu.Lock()
		defer h.eng.mu.Unlock()
		c := h.eng.st.st.Convs["c1"]
		if c == nil {
			t.Fatalf("conversation missing")
		}
		for _, r := range h.eng.st.st.Refs {
			if r.MsgID == p.msgID && r.Kind == fsRefCard {
				refIssue = r.Issue
			}
		}
		return refIssue, h.eng.feishuSharedIssueIDsLocked(c.Bot, c.Project, c.Chat, c.Root), append([]fsRef(nil), h.eng.st.st.Refs...)
	}

	// 正例：确认送达的「已建单 #demo-1」通知是披露事实，开工卡片引用重
	// 绑（归属本就由 slot 与已确认原卡给出）且披露恰为 [demo-1]。fixture
	// 补齐 AppID 后，本轮入站消息与助手回执也按真实入口入账。
	refIssue, ids, refs := run(false)
	if refIssue != "demo-1" {
		t.Fatalf("confirmed notice must leave the start-card ref bound to demo-1, got %q", refIssue)
	}
	if len(ids) != 1 || ids[0] != "demo-1" {
		t.Fatalf("confirmed notice must make exactly demo-1 disclosed, got %v", ids)
	}
	var sawUser, sawAssistant bool
	for _, r := range refs {
		if r.AppID != "cli_card" || r.Chat != "oc_g" {
			t.Fatalf("every recorded ref must carry the entry's bot/chat scope: %+v", r)
		}
		switch r.Kind {
		case fsRefUser:
			sawUser = true
		case fsRefAssistant:
			sawAssistant = true
		}
	}
	if !sawUser || !sawAssistant {
		t.Fatalf("the real entry's user message and assistant reply must be recorded: %+v", refs)
	}
	// 负例：同一让位路径，话题通知未确认送达，同卡进展 PATCH 结果未明（503
	// unknown，不重绑不披露）——台账引用保持归属（#954 slot 证据）但披露零
	// 值，SharedIssues 为空：内部已知绑定不是披露事实。
	refIssue, ids, _ = run(true)
	if refIssue != "demo-1" {
		t.Fatalf("the slot evidence must keep the start-card ref attributed, got %q", refIssue)
	}
	if len(ids) != 0 {
		t.Fatalf("an unconfirmed notice must not create disclosed facts, got %v", ids)
	}
}
