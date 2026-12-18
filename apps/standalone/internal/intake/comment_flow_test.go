package intake

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

func TestIssueDiscussionAcrossChannels(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "登录错位"}, Status: "running"})
	e := mustEngine(t, d, nil, t.TempDir())
	ctx := context.Background()
	empty := httptest.NewRecorder()
	h := Handler{eng: e}
	h.discussion(empty, httptest.NewRequest("GET", "/api/issues/discussion?project=demo&issue=541", nil), "alice")
	if empty.Code != 200 || !strings.Contains(empty.Body.String(), `"messages":[]`) {
		t.Fatal("empty discussion must return a list", empty.Code, empty.Body.String())
	}
	if err := d.Comment(ctx, "demo", "541", p.Comment{Role: "lead", Author: "lead-gh", Text: "Lead 提问：哪个浏览器复现？"}); err != nil {
		t.Fatal(err)
	}
	if err := d.Comment(ctx, "demo", "541", p.Comment{Role: "user", Author: "ext-gh", Text: "外部用户补充：Safari 17 稳定复现"}); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	c := e.st.newConversation("feishu", "sender", "demo", "chat")
	c.Messages = []message{{Role: "user", Text: "建单前的私聊内容"}}
	c.IssueID = "541"
	e.mu.Unlock()
	// The model must never run on a bound topic: this script fails loudly
	// if it is invoked at all.
	e.cfg.Model = []string{"/bin/sh", "-c", "echo unexpected-model-round >&2; exit 3"}
	e.model.argv = e.cfg.Model
	turn, err := e.TalkByFeishu(ctx, FeishuRef{Chat: "chat", Root: "topic"}, "sender", "第二个")
	if err != nil {
		t.Fatal(err)
	}
	if turn.Item == nil || turn.Item.Issue.ID != "541" || turn.Reply != "" {
		t.Fatalf("a running issue must return the item with an empty reply: %+v %q", turn.Item, turn.Reply)
	}
	if len(d.comments) != 3 || d.comments[2].Role != "user" || d.comments[2].Text != "第二个" || d.comments[2].RequestID == "" {
		t.Fatalf("a bound message must be exactly one new user comment: %+v", d.comments)
	}
	rec := httptest.NewRecorder()
	h.discussion(rec, httptest.NewRequest("GET", "/api/issues/discussion?project=demo&issue=541", nil), "alice")
	b := rec.Body.String()
	if rec.Code != 200 || strings.Contains(b, "建单前的私聊内容") {
		t.Fatal(rec.Code, b)
	}
	// The shared view shows the desk comments in order; the bound round
	// adds the user's own words and never an assistant or template comment.
	want := []string{"lead", "Lead 提问：哪个浏览器复现？", "user", "外部用户补充：Safari 17 稳定复现", "user", "第二个"}
	pos := 0
	for _, w := range want {
		i := strings.Index(b[pos:], w)
		if i < 0 {
			t.Fatal("missing or out of order:", w, b)
		}
		pos += i + len(w)
	}
	if strings.Contains(b, "assistant") {
		t.Fatal("a bound round must not write assistant comments:", b)
	}
}

// failDesk injects read/write failures for the desk comment and item paths.
type failDesk struct {
	*mockDesk
	readErr, writeErr, itemErr error
	writeRole                  string // when set, writeErr applies only to comments with this role
}

func (f *failDesk) Comments(ctx context.Context, project, issue string) ([]p.Comment, error) {
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.mockDesk.Comments(ctx, project, issue)
}
func (f *failDesk) Comment(ctx context.Context, project, issue string, c p.Comment) error {
	if f.writeErr != nil && (f.writeRole == "" || f.writeRole == c.Role) {
		return f.writeErr
	}
	return f.mockDesk.Comment(ctx, project, issue, c)
}
func (f *failDesk) Item(ctx context.Context, project, issue string) (p.Item, error) {
	if f.itemErr != nil {
		return p.Item{}, f.itemErr
	}
	return f.mockDesk.Item(ctx, project, issue)
}

func TestIssueCommentFailures(t *testing.T) {
	d := &failDesk{mockDesk: newMockDesk()}
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	e := mustEngine(t, d.mockDesk, nil, t.TempDir())
	e.desk = d // desk failures only; a bound round never runs a model
	ctx := context.Background()
	talk := func() error {
		_, err := e.Talk(ctx, TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "补充说明"})
		return err
	}
	secretErr := errors.New("desk unavailable\nauth failed with s3cret")
	redacted := func(err error, phase string) {
		t.Helper()
		if err == nil || strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), phase) {
			t.Fatalf("expected single-line redacted %s failure, got %v", phase, err)
		}
	}
	// A failed comment write delivers nothing: no comment, no status reply,
	// no action — and the user is told the send itself failed.
	d.writeErr = secretErr
	redacted(talk(), "发送评论")
	if len(d.comments) != 0 || len(d.acts) != 0 {
		t.Fatal("no comment or action may survive the failure", d.comments, d.acts)
	}
	// After the comment write succeeds, a failed status read must neither
	// re-deliver the comment nor misreport a status: the failure names the
	// delivered comment and the read, so nothing invites a resend.
	d.writeErr = nil
	d.itemErr = secretErr
	redacted(talk(), "评论已发送，读取工单状态")
	if len(d.comments) != 1 || d.comments[0].Text != "补充说明" || d.comments[0].RequestID == "" {
		t.Fatalf("exactly one user comment may be delivered: %+v", d.comments)
	}
	if len(d.acts) != 0 {
		t.Fatal("no action may run on a bound topic", d.acts)
	}
}

// A bound conversation delivers the user's words as a comment and never
// runs a model round — even when the model is scripted to call an issue
// action — and never writes an assistant or template comment of its own.
func TestBoundTalkNeverRunsModelOrActs(t *testing.T) {
	d := newMockDesk()
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "登录错位"}, Status: "running"})
	e := mustEngine(t, d, toolCLI(t, "cv_issue_action", `{"action":"reply","text":"非原文"}`, true), t.TempDir())
	ctx := context.Background()
	turn, err := e.Talk(ctx, TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "第二个"})
	if err != nil {
		t.Fatal(err)
	}
	if turn.Item == nil || turn.Reply != "" {
		t.Fatalf("a running issue must return the item with an empty reply: %+v %q", turn.Item, turn.Reply)
	}
	if len(d.comments) != 1 || d.comments[0].Role != "user" || d.comments[0].Text != "第二个" || d.comments[0].RequestID == "" {
		t.Fatalf("expected a single user comment, got %+v", d.comments)
	}
	if len(d.acts) != 0 {
		t.Fatalf("no desk action may run on a bound topic: %+v", d.acts)
	}
}
