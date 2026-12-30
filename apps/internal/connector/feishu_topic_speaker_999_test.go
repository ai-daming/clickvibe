package connector

import (
	"runtime"
	"strings"
	"testing"
)

// F2 回归（#999，候选 2664281989 后仅修本轮）：生产入口（im.message.receive_v1
// webhook → hub.process → TalkByFeishu）在已续接的共享群话题中，把当前发言人
// 的群显示名绑定进原生续接提示。生产入口把 job.Who（复合引擎身份）作为会话
// 身份、job.User（裸 open_id）作为认证发送人传给 FeishuRef.OpenID；发言人标签
// 必须用后者查官方成员表，否则当前轮永远降级为尾号。
func TestFeishuTopicSpeakerLabelBindsCurrentSenderNickname999(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fake requires a POSIX shell")
	}
	sink := newFixtureSink(t)
	ft := newFeishuTest(t, "", nil)
	ft.feishu.setUniqueReplyIDs(true)
	fthub := ft.hub
	// 新成员的 open_id 必须先进入允许名单再入群发言。
	fthub.cfg.AllowedUsers = append(fthub.cfg.AllowedUsers, "ou_lisi9999", "ou_wangwu01")
	// 官方成员表（替身 API）：李四与王五是本群真实显示名。
	ft.feishu.mu.Lock()
	ft.feishu.memberNames["oc_sp"] = map[string]string{
		"ou_a":        "张三",
		"ou_lisi9999": "李四",
		"ou_wangwu01": "王五",
	}
	ft.feishu.mu.Unlock()

	send := func(id, openID, text string) string {
		t.Helper()
		body := fsMsgBody("evt-"+id, id, "om_sp1", "oc_sp", "group", "user", `{"open_id":"`+openID+`"}`, text)
		if s, _ := ft.postEvent(body); s != 200 {
			t.Fatalf("event %s: %d", id, s)
		}
		req := ft.feishu.waitReply(t)
		return req.text
	}

	// 1) 张三建单并确认绑定：形成已续接的共享群话题（native session 复用）。
	ft.eng.cfg.setModel(t, draftScript(testDraftJSON))
	if got := send("om_sp1", "ou_a", "登录超时需要修复"); !strings.Contains(got, "【草稿 v1】") {
		t.Fatalf("draft reply: %q", got)
	}
	ft.eng.cfg.setModel(t, toolCLI(t, "cv_use_draft", "{}", true))
	if got := send("om_sp2", "ou_a", "就按刚才这个做吧"); !strings.Contains(got, "已创建 Issue") {
		t.Fatalf("confirm reply: %q", got)
	}
	if len(ft.desk.created) != 1 {
		t.Fatalf("created %+v", ft.desk.created)
	}
	if cs, err := ft.desk.Comments(t.Context(), "demo", ft.desk.created[0].ID); err != nil || len(cs) != 0 {
		t.Fatalf("binding rounds must stay comment-free: %+v err=%v", cs, err)
	}

	// 2) 新成员李四在已续接的话题中首次发言：提示中的当前发言人标签必须是
	// 真实群昵称 + 稳定尾号，绝不是复合身份查表失败降级的裸尾号。
	ft.eng.cfg.setModel(t, []string{"/bin/sh", "-c", `curl -fsS --noproxy '*' -X PUT --data-binary @- "$1/file/prompt-lisi" >/dev/null
printf '好的，记下了。'`, "dump", sink.url})
	if got := send("om_sp3", "ou_lisi9999", "我这边也遇到了，先补充网关日志"); !strings.Contains(got, "记下了") {
		t.Fatalf("lisi reply: %q", got)
	}
	lisiPrompt := readDump(t, sink, "prompt-lisi")
	wantLisi := "[本条发言人：成员 李四（ID 尾号 9999）]"
	if !strings.Contains(lisiPrompt, wantLisi) {
		t.Fatalf("current speaker's real nickname must enter the resumed prompt: want %q in %q", wantLisi, lisiPrompt)
	}
	if strings.Contains(lisiPrompt, "ou_lisi") {
		t.Fatalf("raw open_id must never surface: %q", lisiPrompt)
	}

	// 3) 两人再插话：每轮提示各自绑定当前发言人的昵称，且共享上下文里
	// 李四的建议带其昵称标签，模型能区分发言人。
	ft.eng.cfg.setModel(t, []string{"/bin/sh", "-c", `curl -fsS --noproxy '*' -X PUT --data-binary @- "$1/file/prompt-wang" >/dev/null
printf '收到。'`, "dump", sink.url})
	if got := send("om_sp4", "ou_wangwu01", "按李四刚才的建议继续"); !strings.Contains(got, "收到") {
		t.Fatalf("wang reply: %q", got)
	}
	ft.eng.cfg.setModel(t, []string{"/bin/sh", "-c", `curl -fsS --noproxy '*' -X PUT --data-binary @- "$1/file/prompt-zhang" >/dev/null
printf '明白。'`, "dump", sink.url})
	if got := send("om_sp5", "ou_a", "我按王五刚才的说法试了一下"); !strings.Contains(got, "明白") {
		t.Fatalf("zhang reply: %q", got)
	}
	// 每轮的当前发言人标签互不相同且与真实身份一致。
	wantWang := "[本条发言人：成员 王五（ID 尾号 " + fsIDTail("ou_wangwu01") + "）]"
	if !strings.Contains(readDump(t, sink, "prompt-wang"), wantWang) {
		t.Fatalf("wang's round must carry his own label %q", wantWang)
	}
	zhangPrompt := readDump(t, sink, "prompt-zhang")
	wantZhang := "[本条发言人：成员 张三（ID 尾号 " + fsIDTail("ou_a") + "）]"
	if !strings.Contains(zhangPrompt, wantZhang) {
		t.Fatalf("zhang's round must carry his own label %q in %q", wantZhang, zhangPrompt)
	}
	// 共享上下文区分发言人：李四与王五的建议各自带昵称标签出现在后续轮提示中。
	if !strings.Contains(zhangPrompt, "成员 李四（ID 尾号 9999）：我这边也遇到了") ||
		!strings.Contains(zhangPrompt, "成员 王五（ID 尾号 "+fsIDTail("ou_wangwu01")+"）：按李四刚才的建议继续") {
		t.Fatalf("resumed prompt must distinguish speakers by nickname labels: %q", zhangPrompt)
	}
	// 任何提示都不得泄漏原始 open_id（允许名单里的 ou_a 本身就出现在
	// 提示的成员表上下文之外不会出现；逐一检查新成员 id）。
	for _, p := range []string{lisiPrompt, readDump(t, sink, "prompt-wang"), zhangPrompt} {
		if strings.Contains(p, "ou_lisi") || strings.Contains(p, "ou_wangwu") {
			t.Fatalf("model prompt must never carry a raw open id: %q", p)
		}
	}
	// 讨论轮零工单评论、零待办破坏。
	if cs, err := ft.desk.Comments(t.Context(), "demo", ft.desk.created[0].ID); err != nil || len(cs) != 0 {
		t.Fatalf("discussion rounds must stay comment-free: %+v err=%v", cs, err)
	}
}
