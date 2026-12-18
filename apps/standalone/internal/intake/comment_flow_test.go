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
	model := []string{"/bin/sh", "-c", `set -eu
p=$(cat)
case "$p" in *Lead*提问*：哪个浏览器复现*外部用户补充*Safari*17*) ;; *) exit 3;; esac
case "$p" in *建单前的私聊内容*) exit 4;; esac
echo 收到补充，继续排查`}
	e.cfg.Model, e.model.argv = model, model
	if _, err := e.TalkByFeishu(ctx, FeishuRef{Chat: "chat", Root: "topic"}, "sender", "第二个"); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.discussion(rec, httptest.NewRequest("GET", "/api/issues/discussion?project=demo&issue=541", nil), "alice")
	b := rec.Body.String()
	if rec.Code != 200 || strings.Contains(b, "建单前的私聊内容") {
		t.Fatal(rec.Code, b)
	}
	want := []string{"lead", "Lead 提问：哪个浏览器复现？", "user", "外部用户补充：Safari 17 稳定复现", "user", "第二个", "assistant", "收到补充，继续排查"}
	pos := 0
	for _, w := range want {
		i := strings.Index(b[pos:], w)
		if i < 0 {
			t.Fatal("missing or out of order:", w, b)
		}
		pos += i + len(w)
	}
}

// failDesk injects read/write failures for the desk comment paths.
type failDesk struct {
	*mockDesk
	readErr, writeErr error
	writeRole         string // when set, writeErr applies only to comments with this role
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

func TestIssueCommentFailures(t *testing.T) {
	d := &failDesk{mockDesk: newMockDesk()}
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "logo"}, Status: "running"})
	e := mustEngine(t, d.mockDesk, nil, t.TempDir())
	e.desk, e.cfg.Model = d, nil // no model round, no desk action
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
	for _, tc := range []struct{ set, phase string }{{"read", "desk"}, {"write", "发送评论"}} {
		if tc.set == "read" {
			d.readErr, d.writeErr = secretErr, nil
		} else {
			d.readErr, d.writeErr = nil, secretErr
		}
		redacted(talk(), tc.phase)
		if len(d.comments) != 0 || len(d.acts) != 0 {
			t.Fatal("no comment or action may survive the failure", d.comments, d.acts)
		}
	}
}

func TestIssueAssistantFailureAfterAction(t *testing.T) {
	d := &failDesk{mockDesk: newMockDesk(), writeErr: errors.New("desk write failed\ns3cret leak"), writeRole: "assistant"}
	d.addItem("demo", p.Item{Issue: p.Issue{ID: "541", Title: "登录错位"}, Status: "running"})
	e := mustEngine(t, d.mockDesk, toolCLI(t, "cv_issue_action", `{"action":"reply","text":"非原文"}`, true), t.TempDir())
	e.desk = d
	ctx := context.Background()
	e.mu.Lock()
	c := e.st.newConversation("feishu", "sender", "demo", "chat")
	c.IssueID = "541"
	e.mu.Unlock()
	_, err := e.Talk(ctx, TalkInput{Project: "demo", Issue: "541", User: "alice", Text: "第二个"})
	if err == nil || strings.Contains(err.Error(), "\n") || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "评论已发送，操作已执行") {
		t.Fatalf("expected redacted post-action assistant-write failure, got %v", err)
	}
	if len(d.comments) != 1 || d.comments[0].Role != "user" || d.comments[0].Text != "第二个" || d.comments[0].RequestID == "" {
		t.Fatalf("expected a single user comment, got %+v", d.comments)
	}
	if len(d.acts) != 1 || d.acts[0].Action != "reply" || d.acts[0].Text != "第二个" || d.acts[0].RequestID != d.comments[0].RequestID || d.acts[0].Issue != "541" {
		t.Fatalf("expected exactly one reply act matching the user comment, got %+v %+v", d.acts, d.comments)
	}
}
