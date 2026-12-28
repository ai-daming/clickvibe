package connector

import (
	"os"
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
//   - a main-discussion round whose prompt injects cv_ticket_note resolves
//     the target issue from the prompt's own trusted association line
//     (no issue number is ever put in the user's words) and relays the
//     verbatim designated text;
//   - a round without personal associations (no cv_ticket_note) clarifies
//     and never sends;
//   - any other round answers as a plain reply.
// The full prompt of every invoke is copied to dump for context assertions.
func feishuRelayScript(dump string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  I=$(sed -n 's/.*已关联以下工单（[^）]*）：#\([A-Za-z0-9_-]*\).*/\1/p' "$P" | head -1)
  [ -n "$I" ] || exit 21
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"issue":"'"$I"'","text":"上传还要支持 HEIC"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '已按你的要求准备转交。'
else
  printf '本次没有发送任何工单评论：目标工单或要逐字发送的内容不明确；如需转交请说明目标工单与逐字内容。'
fi`, "relay", dump}
}

// feishuClarifyScript never sends: even with personal associations and the
// relay tool injected, a vague message must end as a clarification
// question, never a guessed public comment.
func feishuClarifyScript(dump string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
printf '本次没有发送任何工单评论：你想转交什么内容、发到哪个工单？请直接说明，确认后我再发送。'`, "clarify", dump}
}

// feishuWrongTargetScript relays with an explicit but wrong issue id
// (never associated, never disclosed): the tool must refuse and the round
// must end as a clarification with zero writes.
func feishuWrongTargetScript(dump string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"issue":"demo-9","text":"上传还要支持 HEIC"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '本次没有发送任何工单评论：目标工单无效。'
else
  printf '本次没有发送任何工单评论。'
fi`, "wrong", dump}
}

// feishuOmitTargetScript calls cv_ticket_note without an issue while the
// round has several trusted candidates: the tool must refuse (only a
// unique target may omit the number) and the round clarifies.
func feishuOmitTargetScript(dump string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"text":"上传还要支持 HEIC"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '本次没有发送任何工单评论：目标工单不唯一，请指明要转交到哪个工单。'
else
  printf '本次没有发送任何工单评论。'
fi`, "omit", dump}
}

// feishuNamedTargetScript relays to an explicitly named target among
// several trusted candidates; the verbatim content stays the user's words.
func feishuNamedTargetScript(dump, issue string) []string {
	return []string{"/bin/sh", "-c", `set -eu
P=$(mktemp); cat > "$P"
{ [ -f "$1" ] && printf '\n===INVOKE===\n'; cat "$P"; } >> "$1"
if grep -q '<<<RELAY' "$P"; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"cv_authorize_relay","arguments":{}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  printf '已核对转交授权。'
elif [ "${CLICKVIBE_TOOLS#*cv_ticket_note}" != "$CLICKVIBE_TOOLS" ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_ticket_note","arguments":{"issue":"'"$2"'","text":"HEIC 反馈也给 demo-2"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 22
  printf '已按你的要求准备转交。'
else
  printf '本次没有发送任何工单评论。'
fi`, "named", dump, issue}
}

func isIDByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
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
			if art := os.Getenv("CV_ARTIFACT_DIR"); art != "" {
				_ = os.WriteFile(art+"/relay-prompt-fail.txt", buf, 0o644)
			}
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

	// 6) 多个可信候选：Connector 给 demo-2 记入话题内已确认送达的卡片
	// 台账后，可信目标变为两个；省略编号必须澄清，不猜测发送。
	ft.eng.mu.Lock()
	c2 := ft.eng.st.st.Convs["c1"]
	job := fsJob{AppID: c2.Bot, Project: c2.Project, Chat: c2.Chat, Root: c2.Root, User: c2.User, Who: c2.User, Kind: fsChatGrp}
	ft.eng.mu.Unlock()
	if err := ft.hub.recordFSRef(fsCardRef(job, "om_card_demo2", "demo-2", "progress")); err != nil {
		t.Fatalf("record demo-2 card ref: %v", err)
	}
	if ids := disclosedIDs(); len(ids) != 2 {
		t.Fatalf("disclosed bindings after confirmed card, got %v", ids)
	}
	dumpOmit := dir + "/prompt-alice-omit.txt"
	ft.eng.cfg.setModel(t, feishuOmitTargetScript(dumpOmit))
	if got := send("om_r8", "顺便告诉团队，上传还要支持 HEIC"); !strings.Contains(got, "没有发送") {
		t.Fatalf("multi-candidate omit-number relay must clarify, got %q", got)
	}
	if cs := deskUserComments(t, ft.desk, "demo", issue); len(cs) != 1 {
		t.Fatalf("omit round wrote comments: %+v", cs)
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
	if os.Getenv("CV_ARTIFACT_DIR") != "" {
		_ = os.WriteFile(os.Getenv("CV_ARTIFACT_DIR")+"/relay-prompt-ok.txt", []byte(relayPrompt), 0o644)
	}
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
