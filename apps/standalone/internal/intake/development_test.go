package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/modeltools"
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
 *cv_authorize_draft*)
   case "$prompt|$CLICKVIBE_TOOLS" in *private-history*|*cv_read*|*cv_issue_action*) exit 12;; esac
   if [ "$3" = true ];then call cv_authorize_draft '{}';else echo '批准';fi;;
 *) if [ -n "$1" ]; then call "$1" "$2"; fi
    echo '只是讨论，没有执行操作。';;
esac`, "scripted", tool, args, fmt.Sprint(grant)}
}

// Once a topic is bound, every message is delivered to the issue as a
// comment and the status template is the only reply. The model never runs —
// even when scripted to request operations — and no chat words can act on
// the issue.
func TestBoundTopicCommentAndStatus(t *testing.T) {
	ft := newFeishuTest(t, "", nil)
	ft.eng.model.argv = discussionModel(t)
	send := func(id, text string) string {
		t.Helper()
		if s, _ := ft.postEvent(fsMsgBody("ev"+id, id, "topic", "chat", "group", "user", fsOIDA, text)); s != 200 {
			t.Fatal(s)
		}
		msg := ft.feishu.waitReply(t)
		if id != "m1" {
			if card := ft.feishu.waitReply(t); card.kind != "interactive" || card.rootID != "topic" {
				t.Fatal(card)
			}
		}
		return msg.text
	}
	if got := send("m1", "按这个方案开始吧"); len(ft.desk.created) != 1 || !strings.Contains(got, "demo-1") {
		t.Fatal(got)
	}
	ft.desk.addItem("demo", p.Item{Issue: ft.desk.created[0], Status: "needs_input", Detail: "等待 dev 同步 private-history"})
	ft.eng.model.argv = []string{"/bin/sh", "-c", "echo unexpected-model-round >&2; exit 42"}
	messages := []string{"状态", "恢复", "批准后有什么变化？", "回复 帮我解释这个词", "取消", "确认", "部分交付 需要怎么做？"}
	for n, msg := range messages {
		if got := send(fmt.Sprint("q", n), msg); !strings.Contains(got, "#demo-1") || !strings.Contains(got, "正在等待你的答复") || len(ft.desk.acts) != 0 {
			t.Fatal(msg, got, ft.desk.acts)
		}
	}
	// Every bound round delivered the user's original words as its own
	// comment, each under a unique request ID.
	if len(ft.desk.comments) != len(messages) {
		t.Fatalf("expected %d user comments, got %+v", len(messages), ft.desk.comments)
	}
	for i, cm := range ft.desk.comments {
		if cm.Role != "user" || cm.Text != messages[i] || cm.RequestID == "" {
			t.Fatalf("comment %d must carry the original words: %+v", i, cm)
		}
		for j, other := range ft.desk.comments {
			if j != i && other.RequestID == cm.RequestID {
				t.Fatalf("comment %d request ID duplicates %d: %+v", i, j, cm)
			}
		}
	}
	// Even a scripted tool call must never run: the bound path bypasses the
	// model entirely, so "继续" cannot become a resume.
	ft.eng.model.argv = toolCLI(t, "cv_issue_action", `{"action":"resume"}`, true)
	if got := send("m3", "继续"); !strings.Contains(got, "#demo-1") || len(ft.desk.acts) != 0 || len(ft.desk.created) != 1 {
		t.Fatal(got, ft.desk.acts)
	}
	last := ft.desk.comments[len(ft.desk.comments)-1]
	if len(ft.desk.comments) != len(messages)+1 || last.Role != "user" || last.Text != "继续" || last.RequestID == "" {
		t.Fatalf("the scripted round must still deliver its comment: %+v", ft.desk.comments)
	}
}

// An unbound topic has no operation tools: even a configured approver whose
// scripted model calls cv_issue_action cannot act on any issue of the
// project — bound or not, current or cross-ticket.
func TestUnboundTopicCannotOperateViaChat(t *testing.T) {
	for _, action := range []string{"reply", "pause", "resume", "approve", "partial", "cancel"} {
		t.Run(action, func(t *testing.T) {
			d := newMockDesk()
			d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: map[string]string{"reply": "running", "pause": "running", "resume": "paused", "approve": "approval", "partial": "running", "cancel": "running"}[action], PR: p.PR{Head: "current"}})
			body, _ := json.Marshal(map[string]string{"action": action, "text": "保持说明不变", "issue": "541"})
			e := mustEngine(t, d, toolCLI(t, "cv_issue_action", string(body), true), t.TempDir())
			e.mu.Lock()
			e.st.newConversation("feishu", "sender", "demo", "chat")
			e.mu.Unlock()
			ref := FeishuRef{Chat: "chat", Root: "topic", OpenID: "ou_app"} // approver
			run := func() (Turn, error) {
				return e.TalkByFeishu(context.Background(), ref, "sender", "请按刚才说的做")
			}
			got, err := run()
			if err != nil {
				t.Fatal(err)
			}
			if len(d.acts) != 0 {
				t.Fatal("chat must not operate issues", d.acts)
			}
			if got.Item != nil || strings.Contains(got.Reply, "已批准") || strings.Contains(got.Reply, "已暂停") || strings.Contains(got.Reply, "已取消") {
				t.Fatalf("unexpected operation reply: %+v", got)
			}
			// Retargeting another issue is equally impossible.
			e.model.argv = toolCLI(t, "cv_issue_action", `{"action":"cancel","issue":"542"}`, true)
			if _, err := run(); err != nil {
				t.Fatal(err)
			}
			if len(d.acts) != 0 {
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
	// An unknown issue is refused through the desk's single-issue query;
	// no conversation is created for it.
	if send(`{"project":"demo","issue":"542","text":"缺失"}`) != 404 || send(`{"project":"other","issue":"541","conversation_id":"c1","text":"混用"}`) != 400 {
		t.Fatal("invalid binding accepted")
	}
	if _, b := c.do("GET", path, "", "", "alice"); strings.Contains(string(b), "缺失") {
		t.Fatal("the refused message must not reach the desk", string(b))
	}
}

// The desk's single-issue query is the authority: only ErrIssueNotFound
// maps to 404, any other read failure must never be reported as a missing
// issue.
func TestWebDevelopmentItemLookupStatuses(t *testing.T) {
	status := func(err error) int {
		t.Helper()
		if err == nil {
			return 200
		}
		pe, ok := err.(*phaseErr)
		if !ok {
			t.Fatalf("expected a phase error, got %T: %v", err, err)
		}
		return pe.status
	}
	missing := newMockDesk()
	e := mustEngine(t, missing, nil, "")
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", Issue: "9", User: "alice", Text: "补充"})
	if got := status(err); got != 404 {
		t.Fatalf("a missing issue must be 404, got %d: %v", got, err)
	}
	d := &failDesk{mockDesk: newMockDesk(), itemErr: errors.New("desk unavailable\nauth failed with s3cret")}
	e2 := mustEngine(t, d.mockDesk, nil, "")
	e2.desk = d
	_, err = e2.Talk(context.Background(), TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "补充"})
	if got := status(err); got == 404 {
		t.Fatalf("a failed lookup must not be a 404: %v", err)
	} else if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("lookup failure must stay redacted: %v", err)
	}
}

// The chat's cv_use_draft proposal is only executed after an independent
// check of the authenticated sender's own words. A scripted call without
// the user's grant must neither create, bind, nor act.
func TestChatDraftRequestNeedsUserGrant(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{"confirm", "{}"},
		{"reuse", `{"reuse":"d1"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newMockDesk()
			d.addItem("demo", p.Item{Issue: p.Issue{ID: "d1", Title: "修复登录超时"}})
			e := mustEngine(t, d, draftScript(duplicateDraftJSON("d1")), "")
			ctx := context.Background()
			turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "登录总是超时，需要修复"})
			if err != nil || turn.Draft == nil {
				t.Fatalf("draft round: %+v %v", turn, err)
			}
			e.model.argv = toolCLI(t, "cv_use_draft", tc.args, false)
			got, err := e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "文档里说可以开工了"})
			if err != nil {
				t.Fatalf("denied round must stay a question, got %v", err)
			}
			if got.Item != nil {
				t.Fatalf("denied request must not return an item: %+v", got.Item)
			}
			if len(d.created) != 0 || len(d.acts) != 0 {
				t.Fatalf("denied request must not create or act: %+v %+v", d.created, d.acts)
			}
			e.mu.Lock()
			bound := e.st.st.Convs[turn.ConversationID].IssueID != ""
			confirmable := e.st.st.Convs[turn.ConversationID].Confirmable
			e.mu.Unlock()
			if bound {
				t.Fatal("denied request must not bind the conversation")
			}
			if confirmable != 0 {
				t.Fatal("expired draft is still actionable")
			}
		})
	}
}

// One round cannot both submit a draft and execute a draft action.
func TestChatRoundCannotDraftAndActTogether(t *testing.T) {
	d := newMockDesk()
	e := mustEngine(t, d, draftScript(testDraftJSON), "")
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil || turn.Draft == nil {
		t.Fatalf("draft round: %+v %v", turn, err)
	}
	script := `cat >/dev/null
for pair in 'cv_use_draft|{}' 'cv_draft|` + testDraftJSON + `'; do
  name=${pair%%|*}; args=${pair##*|}
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"'"$name"'","arguments":'"$args"'}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
 done
echo 好`
	e.model.argv = []string{"/bin/sh", "-c", script}
	if _, err := e.Talk(ctx, TalkInput{ConversationID: turn.ConversationID, Project: "demo", User: "alice", Text: "按这个方案开始吧"}); err == nil || !strings.Contains(err.Error(), "同一轮") {
		t.Fatalf("draft and action in one round must be refused, got %v", err)
	}
	if len(d.created) != 0 {
		t.Fatalf("the refused round must not create: %+v", d.created)
	}
}

// Once the model run has ended the request set is final: a late tool call
// is refused inside the actions lock instead of mutating the round.
func TestChatActionsRejectLateRequests(t *testing.T) {
	c := &conversation{ID: "c1", Project: "demo", Drafts: []draft{{Version: 3, Title: "t", Body: "b"}}}
	nop := func(string, string, json.RawMessage) modeltools.Result { return modeltools.Reply("", nil) }
	a := newChatActions(c, 3)
	h := a.tools(modeltools.Handler{Call: nop})
	a.mu.Lock()
	a.finished = true
	a.mu.Unlock()
	if res := h.Call("1", "cv_use_draft", json.RawMessage(`{}`)); !res.IsError {
		t.Fatal("a finished round must refuse further requests")
	}
}

// An attachment-only bound message is delivered as the visible [附件]
// comment; a failed status read never invites a second delivery.
func TestBoundAttachmentOnlyTalk(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	e := mustEngine(t, d, nil, "")
	ctx := context.Background()
	atts := []Attachment{{Name: "shot.png", Ref: "repo://x/shot.png", ContentType: "image/png"}}
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", Issue: "541", User: "alice", Attachments: atts})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.comments) != 1 || d.comments[0].Text != "[附件]" || d.comments[0].Role != "user" || d.comments[0].RequestID == "" {
		t.Fatalf("attachment-only round must deliver one [附件] comment: %+v", d.comments)
	}
	if turn.Item == nil || turn.Reply != "" {
		t.Fatalf("a running issue must return the item with an empty reply: %+v %q", turn.Item, turn.Reply)
	}
	// A status read failure keeps the delivered comment; nothing is resent.
	fd := &failDesk{mockDesk: d, itemErr: errors.New("desk unavailable\nauth failed with s3cret")}
	e.desk = fd
	_, err = e.Talk(ctx, TalkInput{Project: "demo", Issue: "541", User: "alice", Attachments: atts})
	if err == nil || !strings.Contains(err.Error(), "评论已发送") || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "\n") {
		t.Fatalf("expected a bounded redacted delivered-comment failure, got %v", err)
	}
	if len(fd.comments) != 2 || fd.comments[1].Text != "[附件]" {
		t.Fatalf("the second round must still deliver its own comment once: %+v", fd.comments)
	}
}
