package intake

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// Model decisions are scripted by the test, never derived from the user's words.
func toolCLI(t *testing.T, tool string, args string, grant bool) []string {
	t.Helper()
	return []string{"/bin/sh", "-c", `set -eu
prompt=$(cat)
call() {
 curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"'"$1"'","arguments":'"$2"'}}' "$CLICKVIBE_MCP" >/dev/null
}
case "$CLICKVIBE_TOOLS" in
 *cv_authorize_action*)
   case "$prompt|$CLICKVIBE_TOOLS" in *private-history*|*cv_read*|*cv_issue_action*) exit 12;; esac
   if [ "$3" = true ] && [ "$2" = '{"action":"resume"}' ]; then
    case "$prompt" in *等待输入*|*已暂停*) ;; *) exit 13;; esac
   fi
   if [ "$3" = true ];then call cv_authorize_action '{}';else echo '批准';fi;;
 *) if [ -n "$1" ]; then call "$1" "$2"; fi
    echo '只是讨论，没有执行操作。';;
esac`, "scripted", tool, args, fmt.Sprint(grant)}
}

func TestBoundTopicNaturalLanguage(t *testing.T) {
	ft := newFeishuTest(t, "", nil)
	ft.eng.model.argv = discussionModel(t)
	send := func(id, text string) string {
		t.Helper()
		if s, _ := ft.postEvent(fsMsgBody("ev"+id, id, "topic", "chat", "group", "user", fsOIDA, text)); s != 200 {
			t.Fatal(s)
		}
		return ft.feishu.waitReply(t).text
	}
	if got := send("m1", "按这个方案开始吧"); len(ft.desk.created) != 1 || !strings.Contains(got, "demo-1") {
		t.Fatal(got)
	}
	ft.desk.addItem("demo", p.Item{Issue: ft.desk.created[0], Status: "needs_input", Detail: "等待 dev 同步 private-history"})
	ft.eng.model.argv = []string{"/bin/sh", "-c", `set -eu
p=$(cat)
case "$CLICKVIBE_TOOLS" in *cv_draft*|*cv_create_issue*) exit 2;; esac
case "$p" in *demo-1*private-history*) echo "正在等 dev";; *) exit 3;; esac`}
	for n, msg := range []string{"状态", "恢复", "批准后有什么变化？", "回复 帮我解释这个词", "取消", "确认", "部分交付 需要怎么做？"} {
		if got := send(fmt.Sprint("q", n), msg); !strings.Contains(got, "正在等 dev") || len(ft.desk.acts) != 0 {
			t.Fatal(msg, got, ft.desk.acts)
		}
	}
	ft.eng.model.argv = toolCLI(t, "cv_issue_action", `{"action":"resume"}`, false)
	if got := send("m2", "先别恢复，等一下"); len(ft.desk.acts) != 0 || strings.Contains(got, "已恢复") {
		t.Fatal(got)
	}
	ft.eng.model.argv = toolCLI(t, "cv_issue_action", `{"action":"resume"}`, true)
	if got := send("m3", "继续"); !strings.Contains(got, "demo-1") || len(ft.desk.acts) != 1 || ft.desk.acts[0].Action != "resume" || ft.desk.acts[0].Text != "继续" || ft.desk.acts[0].Issue != "demo-1" || len(ft.desk.created) != 1 {
		t.Fatal(got, ft.desk.acts)
	}
}

func TestDeveloperToolScope(t *testing.T) {
	for _, action := range []string{"reply", "pause", "resume", "approve", "partial", "cancel"} {
		t.Run(action, func(t *testing.T) {
			d := newMockDesk()
			d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: map[string]string{"reply": "running", "pause": "running", "resume": "paused", "approve": "approval", "partial": "running", "cancel": "running"}[action], PR: p.PR{Head: "current"}})
			body, _ := json.Marshal(map[string]string{"action": action, "text": "保持说明不变"})
			e := mustEngine(t, d, toolCLI(t, "cv_issue_action", string(body), true), t.TempDir())
			e.mu.Lock()
			c := e.st.newConversation("feishu", "sender", "demo", "chat")
			c.IssueID = "541"
			e.mu.Unlock()
			ref := FeishuRef{Chat: "chat", Root: "topic"}
			run := func() (Turn, error) {
				return e.TalkByFeishu(context.Background(), ref, "sender", "请按刚才说的做")
			}
			if action == "approve" || action == "partial" {
				_, _ = run()
				if len(d.acts) != 0 {
					t.Fatal("missing permissions", d.acts)
				}
				ref.OpenID = "ou_app"
			}
			if got, err := run(); err != nil || len(d.acts) != 1 || d.acts[0].Issue != "541" || d.acts[0].Action != action || (action == "approve" && d.acts[0].Head != "current") {
				t.Fatal(err, got, d.acts)
			}
			e.model.argv = toolCLI(t, "cv_issue_action", `{"action":"cancel","issue":"542"}`, true)
			_, _ = run()
			if len(d.acts) != 1 {
				t.Fatal("model changed target", d.acts)
			}
		})
	}
}

func TestWebDevelopmentIsScoped(t *testing.T) {
	srv := newTestServer(t, func(d *mockDesk) {
		for _, name := range []string{"demo", "other"} {
			d.addItem(name, p.Item{Issue: p.Issue{ID: "541", Title: name}, Status: "running"})
		}
	}, "正在讨论")
	c := newClient(t, srv)
	path := "/api/issues/discussion?project=demo&issue=541"
	send := func(s string) int {
		res, _ := c.do("POST", "/api/conversations/talk", "application/json", s, "alice")
		return res.StatusCode
	}
	if send(`{"project":"demo","issue":"541","text":"私有讨论"}`) != 200 {
		t.Fatal("no chat for existing issue")
	}
	// Development comments on the same issue are shared; drafts and
	// pre-binding private chat never appear in the discussion view.
	for _, u := range []string{"alice", "bob"} {
		res, b := c.do("GET", path, "", "", u)
		if res.StatusCode != 200 || !strings.Contains(string(b), "私有讨论") || strings.Contains(string(b), "\"drafts\":[") {
			t.Fatal(res.StatusCode, string(b))
		}
	}
	// Comments are scoped exactly to project/issue, never a prefix match.
	for _, tc := range []string{
		"/api/issues/discussion?project=demo&issue=5410",
		"/api/issues/discussion?project=other&issue=541",
		"/api/issues/discussion?project=demo&issue=542",
	} {
		if _, b := c.do("GET", tc, "", "", "alice"); strings.Contains(string(b), "私有讨论") {
			t.Fatal("comment leaked across issues:", tc, string(b))
		}
	}
	if send(`{"project":"demo","issue":"542","text":"缺失"}`) != 404 || send(`{"project":"other","issue":"541","conversation_id":"c1","text":"混用"}`) != 400 {
		t.Fatal("invalid binding accepted")
	}
}
