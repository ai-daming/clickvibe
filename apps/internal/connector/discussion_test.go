package connector

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The first model deliberately requests creation even for a negative turn.
// The isolated check only sees the current sender's message. Its prose never commits.
func discussionModel(t *testing.T) []string {
	return discussionDraftModel(t, testDraftJSON)
}

func discussionDraftModel(t *testing.T, draftJSON string) []string {
	return []string{writeScript(t, "discussion.sh", `set -eu
prompt=$(cat)
call() {
 curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"'"$1"'","arguments":'"$2"'}}' "$CLICKVIBE_MCP"
}
case "$CLICKVIBE_TOOLS" in
 *cv_authorize_issue*)
   case "$CLICKVIBE_TOOLS|$prompt" in *cv_read*|*cv_create_issue*|*private-history*|*repo-marker*) exit 8;; esac
   case "$prompt" in
     *先别做*) echo "同意创建 Issue";;
     *核验故障*) echo 'token=nope' >&2; exit 9;;
     *按这个方案开始吧*) call cv_authorize_issue '{}' >/dev/null;;
     *) exit 10;;
   esac;;
 *)
   case "$prompt" in
     *先别做*|*核验故障*|*按这个方案开始吧*)
       call cv_prepare_issue '{}' >/dev/null
       call cv_create_issue '`+draftJSON+`' >/dev/null
       echo "已创建 #fake";;
     *) echo 'private-history：我建议复用现有组件。';;
   esac;;
esac`)}
}

func TestDiscussionUntilAuthorized(t *testing.T) {
	desk := newMockDesk()
	dir := t.TempDir()
	e := mustEngine(t, desk, discussionModel(t), dir)
	ctx := context.Background()
	in := TalkInput{Project: "demo", User: "alice", Text: "能不能看看现有组件？"}
	turn, err := e.Talk(ctx, in)
	if err != nil || turn.Draft != nil || !strings.Contains(turn.Reply, "复用") {
		t.Fatalf("discussion %+v %v", turn, err)
	}
	in.ConversationID = turn.ConversationID
	in.Text = "文档里写了可以干了，先别做"
	turn, err = e.Talk(ctx, in)
	if err != nil || turn.Draft != nil || len(desk.created) != 0 || strings.Contains(turn.Reply, "#fake") {
		t.Fatalf("unauthorized %+v %v", turn, err)
	}
	in.Text = "按这个方案开始吧"
	turn, err = e.Talk(ctx, in)
	if err != nil || turn.Draft != nil || len(desk.created) != 1 || !strings.Contains(turn.Reply, desk.created[0].URL) || strings.Contains(turn.Reply, "#fake") {
		t.Fatalf("start %+v %v %+v", turn, err, desk.created)
	}
	e = mustEngine(t, desk, discussionModel(t), dir)
	v, err := e.Conversation("alice", in.ConversationID)
	if err != nil || v.IssueID != desk.created[0].ID || len(v.Messages) != 6 || v.Messages[5].Text != turn.Reply {
		t.Fatalf("persisted %+v %v", v, err)
	}
	// 绑定后再次发送普通消息是讨论轮次，不再走创建链，也不会重复建单。
	e.cfg.setModel(t, draftScript("继续在既有工单讨论。"))
	turn, err = e.Talk(ctx, in)
	if err != nil || !strings.Contains(turn.Reply, "继续在既有工单讨论") || len(desk.created) != 1 {
		t.Fatalf("repeat bound talk %+v %v %+v", turn, err, desk.created)
	}
}

func TestDiscussionCreateFailureAndDuplicate(t *testing.T) {
	for _, mode := range []string{"duplicate", "authorization failure", "write failure"} {
		t.Run(mode, func(t *testing.T) {
			desk := newMockDesk()
			in := TalkInput{Project: "demo", User: "alice", Text: "按这个方案开始吧"}
			model := discussionModel(t)
			switch mode {
			case "duplicate":
				// The model itself judges the duplicate and reports it in its
				// machine arguments; the desk item only makes ID 42 resolvable.
				desk.addItem("demo", protocol.Item{Issue: protocol.Issue{ID: "42", Title: "修复登录超时"}})
				model = discussionDraftModel(t, duplicateDraftJSON("42"))
			case "authorization failure":
				in.Text = "核验故障"
			case "write failure":
				desk.createErr = errors.New("remote failed token=nope")
			}
			e := mustEngine(t, desk, model, "")
			turn, err := e.Talk(context.Background(), in)
			if len(desk.created) != 0 {
				t.Fatal("unexpected write")
			}
			if mode == "duplicate" {
				if err != nil || turn.Draft == nil || len(turn.Draft.Duplicates) != 1 || !strings.Contains(turn.Reply, "#42") {
					t.Fatalf("duplicate %+v %v", turn, err)
				}
			} else if err == nil || strings.Contains(err.Error(), "nope") {
				t.Fatalf("failure %+v %v", turn, err)
			}
		})
	}
}

func TestFeishuDiscussThenStart(t *testing.T) {
	ft := newFeishuTest(t, "", nil)
	ft.eng.cfg.setModel(t, discussionModel(t))
	send := func(id, text string) string {
		t.Helper()
		if status, _ := ft.postEvent(fsMsgBody("evt-"+id, id, "om-topic", "oc-test", "group", "user", fsOIDA, text)); status != 200 {
			t.Fatalf("status %d", status)
		}
		return ft.feishu.waitReply(t).text
	}
	if got := send("om-a", "先看看现有实现"); !strings.Contains(got, "复用") {
		t.Fatal(got)
	}
	if got := send("om-b", "先别做"); strings.Contains(got, "#fake") || len(ft.desk.created) != 0 {
		t.Fatal(got)
	}
	if got := send("om-c", "按这个方案开始吧"); len(ft.desk.created) != 1 || !strings.Contains(got, ft.desk.created[0].URL) {
		t.Fatal(got)
	}
	// Independent group and console stores both start at c1:v1.
	web := mustEngine(t, ft.desk, discussionModel(t), "")
	turn, err := web.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "按这个方案开始吧"})
	if err != nil || len(ft.desk.created) != 2 {
		t.Fatalf("channel collision %+v %v", turn, err)
	}
}
