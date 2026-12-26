package connector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// talkRef is the quiet one-round stream stub used by the record-reference
// tests: every round ends with a plain reply, so assertions read the
// persisted conversation instead of the round stream.
func talkRefStream(t *testing.T) streamFunc {
	return func(_ context.Context, _ dialog.Request, _ func(string, string)) (dialog.Response, error) {
		return dialog.Response{Question: "好的"}, nil
	}
}

func phaseStatus(t *testing.T, err error) int {
	t.Helper()
	var pe *dialog.PhaseError
	if !errors.As(err, &pe) {
		t.Fatalf("expected phase error, got %v", err)
	}
	return pe.Status
}

// The quoted record joins the round as bounded context on the assistant
// path only: the exact identity is echoed on the persisted message, the
// desk is never written, and ordinary sends keep no record at all.
func TestTalkRecordQuoteJoinsAssistantRound(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12", Title: "标题", URL: "u"}, Status: "available"})
	if err := desk.Comment(context.Background(), "demo", "12", protocol.Comment{Role: "lead", Text: "请确认目录结构", RequestID: "q1"}); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
	comments, _ := desk.Comments(context.Background(), "demo", "12")
	ref := protocol.TicketRecordRef{IssueID: "12", CommentID: comments[0].ID}
	e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
	turn, err := e.Talk(context.Background(), TalkInput{
		Project: "demo", User: "alice", Text: "这条评论是什么意思？", Record: &ref,
	})
	if err != nil {
		t.Fatalf("talk with record: %v", err)
	}
	_ = turn
	e.mu.Lock()
	conv := e.st.st.Convs[turn.ConversationID]
	var user message
	for _, m := range conv.Messages {
		if m.Role == "user" {
			user = m
		}
	}
	e.mu.Unlock()
	if !strings.Contains(user.Text, "[引用 demo #12 评论") || !strings.Contains(user.Text, "请确认目录结构") {
		t.Fatalf("quote missing from model context: %q", user.Text)
	}
	if !strings.Contains(user.Text, "[引用结束]\n\n这条评论是什么意思？") {
		t.Fatalf("user words must follow the quote block: %q", user.Text)
	}
	if user.Record == nil || user.Record.CommentID != ref.CommentID || user.Record.IssueID != "12" {
		t.Fatalf("record echo lost: %+v", user.Record)
	}
	// No desk write: the comment list gained nothing, and no user comment
	// appeared on the referenced ticket.
	now, _ := desk.Comments(context.Background(), "demo", "12")
	if len(now) != len(comments) {
		t.Fatalf("record quote must never comment on the desk: %d -> %d", len(comments), len(now))
	}
}

// A record on an existing conversation must point at one of that
// conversation's own associations; anything else is refused before the
// round and never falls into the legacy comment path.
func TestTalkRecordRequiresAssociationOnExistingConversation(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "available"})
	if err := desk.Comment(context.Background(), "demo", "12", protocol.Comment{Role: "lead", Text: "评注", RequestID: "q0"}); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
	comments, _ := desk.Comments(context.Background(), "demo", "12")
	e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
	first, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("seed talk: %v", err)
	}
	ref := protocol.TicketRecordRef{IssueID: "12", CommentID: comments[0].ID}
	_, err = e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: first.ConversationID, Text: "追问", Record: &ref})
	if got := phaseStatus(t, err); got != 403 {
		t.Fatalf("unassociated record on existing conversation: status %d, err %v", got, err)
	}
	// After the conversation really owns the association and the channel is
	// opted into post-binding discussion, the same reference is accepted.
	e.mu.Lock()
	e.cfg.WebDiscussion = true
	e.st.st.Convs[first.ConversationID].associateIssue("12", "u", time.Now())
	e.mu.Unlock()
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: first.ConversationID, Text: "追问", Record: &ref}); err != nil {
		t.Fatalf("associated record rejected: %v", err)
	}
}

// A new conversation opened from a ticket detail with a quote has no
// association yet: the reference is validated by project only.
func TestTalkRecordNewConversationValidatesByProject(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "available"})
	if err := desk.Comment(context.Background(), "demo", "12", protocol.Comment{Role: "lead", Text: "评注", RequestID: "q0"}); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
	comments, _ := desk.Comments(context.Background(), "demo", "12")
	e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
	ref := protocol.TicketRecordRef{IssueID: "12", CommentID: comments[0].ID}
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "就这条评论提问", Record: &ref})
	if err != nil {
		t.Fatalf("new conversation with record: %v", err)
	}
	e.mu.Lock()
	linked := e.st.st.Convs[turn.ConversationID].hasIssue("12")
	e.mu.Unlock()
	// The quote is context, not an association: the record never links the
	// conversation to the ticket by itself.
	if linked {
		t.Fatalf("record reference must not create an association")
	}
	// Unknown ticket in the project is an explicit 404, not a silent round.
	bad := protocol.TicketRecordRef{IssueID: "999", CommentID: "x"}
	_, err = e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "问", Record: &bad})
	if got := phaseStatus(t, err); got != 404 {
		t.Fatalf("unknown referenced ticket: status %d, err %v", got, err)
	}
}

// A development send keeps the legacy explicit comment path: it carries no
// record, and an issue-bound payload with one is refused before any write.
func TestTalkRecordRejectedOnDevelopmentPath(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "available"})
	e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
	ref := protocol.TicketRecordRef{IssueID: "12", CommentID: "demo/12/1"}
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Issue: "12", Text: "留言", Record: &ref})
	if got := phaseStatus(t, err); got != 400 {
		t.Fatalf("record on development send: status %d, err %v", got, err)
	}
	comments, _ := desk.Comments(context.Background(), "demo", "12")
	if len(comments) != 0 {
		t.Fatalf("misrouted request must not write the desk: %+v", comments)
	}
}

// A channel that is not opted into post-binding discussion fails the
// record-carrying question explicitly, like any other bound-conversation
// talk — it never degrades into a desk comment.
func TestTalkRecordFailsExplicitlyWhenDiscussionDisabled(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "available"})
	if err := desk.Comment(context.Background(), "demo", "12", protocol.Comment{Role: "lead", Text: "待确认", RequestID: "q1"}); err != nil {
		t.Fatalf("seed comment: %v", err)
	}
	// stubStreamEngine leaves WebDiscussion unset, so a Web conversation
	// bound to an issue is not opted in (#952 legacy default).
	e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"}); err != nil {
		t.Fatalf("seed talk: %v", err)
	}
	// The conversation binds through the development path, the only Web
	// route that writes the desk.
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Issue: "12", Text: "开发留言"}); err != nil {
		t.Fatalf("development send: %v", err)
	}
	e.mu.Lock()
	conv := e.webChat("alice", "demo", "12")
	e.mu.Unlock()
	if conv == nil {
		t.Fatalf("no bound conversation found")
	}
	comments, _ := desk.Comments(context.Background(), "demo", "12")
	before := len(comments)
	ref := protocol.TicketRecordRef{IssueID: "12", CommentID: comments[0].ID}
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: conv.ID, Text: "继续问", Record: &ref})
	if got := phaseStatus(t, err); got != 409 {
		t.Fatalf("record with discussion disabled: status %d, err %v", got, err)
	}
	comments, _ = desk.Comments(context.Background(), "demo", "12")
	if len(comments) != before {
		t.Fatalf("disabled discussion must not fall into the comment path: %d -> %d", before, len(comments))
	}
}

// Exact identity: an unknown locator is an explicit 404 and an ambiguous
// payload (more than one locator) is a 400 — never a guessed quote.
func TestTalkRecordLocatorShape(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "available"})
	e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
	unknown := protocol.TicketRecordRef{IssueID: "12", CommentID: "demo/12/missing"}
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "问", Record: &unknown})
	if got := phaseStatus(t, err); got != 404 {
		t.Fatalf("unknown comment locator: status %d, err %v", got, err)
	}
	both := protocol.TicketRecordRef{IssueID: "12", CommentID: "a", EventID: "b"}
	_, err = e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "问", Record: &both})
	if got := phaseStatus(t, err); got != 400 {
		t.Fatalf("two locators: status %d, err %v", got, err)
	}
	question := protocol.TicketRecordRef{IssueID: "12", QuestionID: "q1"}
	_, err = e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "问", Record: &question})
	if got := phaseStatus(t, err); got != 400 {
		t.Fatalf("question without todo: status %d, err %v", got, err)
	}
}

// The event and commit locators resolve through the same journaled log the
// issue view reads; the todo/question locator resolves through the desk's
// items and the question comment.
func TestTalkRecordEventCommitTodoQuotes(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "available", QuestionID: "q1"})
	desk.events = append(desk.events, protocol.Event{Project: "demo", Issue: "12", ID: "ev1", Kind: "done", Text: "完成了", Commits: []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}})
	if err := desk.Comment(context.Background(), "demo", "12", protocol.Comment{Role: "lead", Text: "等待确认：要继续吗？", RequestID: "q1"}); err != nil {
		t.Fatalf("seed question: %v", err)
	}
	e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
	cases := []protocol.TicketRecordRef{
		{IssueID: "12", EventID: "ev1"},
		{IssueID: "12", CommitOID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{IssueID: "12", TodoID: "12"},
		{IssueID: "12", TodoID: "12", QuestionID: "q1"},
	}
	for _, ref := range cases {
		turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: "", Text: "说明一下", Record: &ref})
		if err != nil {
			t.Fatalf("record %+v: %v", ref, err)
		}
		e.mu.Lock()
		var user message
		for _, m := range e.st.st.Convs[turn.ConversationID].Messages {
			if m.Role == "user" {
				user = m
			}
		}
		e.mu.Unlock()
		if !strings.Contains(user.Text, "[引用 demo #12") || !strings.Contains(user.Text, "[引用结束]") {
			t.Fatalf("record %+v produced no quote: %q", ref, user.Text)
		}
		if user.Record == nil || *user.Record != ref {
			t.Fatalf("record %+v echo lost: %+v", ref, user.Record)
		}
	}
	// The pending question's own words are quoted through its comment.
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "bob", Text: "说明一下", Record: &protocol.TicketRecordRef{IssueID: "12", TodoID: "12", QuestionID: "q1"}})
	if err != nil {
		t.Fatalf("question record: %v", err)
	}
	e.mu.Lock()
	var user message
	for _, m := range e.st.st.Convs[turn.ConversationID].Messages {
		if m.Role == "user" {
			user = m
		}
	}
	e.mu.Unlock()
	if !strings.Contains(user.Text, "等待确认：要继续吗？") {
		t.Fatalf("question text missing from quote: %q", user.Text)
	}
	// A stale question binding fails explicitly.
	stale := protocol.TicketRecordRef{IssueID: "12", TodoID: "12", QuestionID: "q9"}
	_, err = e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "问", Record: &stale})
	if got := phaseStatus(t, err); got != 404 {
		t.Fatalf("stale question: status %d, err %v", got, err)
	}
}

// The multipart payload accepts the record field like JSON, so the console
// can quote with attachments in one submission.
func TestTalkRecordMultipartPayload(t *testing.T) {
	var body bytes.Buffer
	m := multipart.NewWriter(&body)
	if err := m.WriteField("payload", `{"project":"demo","text":"带附件提问","record":{"issue_id":"12","comment_id":"demo/12/1"}}`); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/api/conversations/talk", &body)
	r.Header.Set("Content-Type", m.FormDataContentType())
	var req talkRequest
	files, err := parseTalk(r, &req)
	if err != nil {
		t.Fatalf("parseTalk: %v", err)
	}
	if req.Record == nil || req.Record.IssueID != "12" || req.Record.CommentID != "demo/12/1" {
		t.Fatalf("multipart record lost: %+v", req.Record)
	}
	if len(files) != 0 {
		t.Fatalf("unexpected files: %+v", files)
	}
}

// The note path (talk's issue branch) keeps the desk's reply-guard
// sentinels distinguishable: a stale expected_wait_id is a locally
// decidable 409 with nothing written, while an unknown outcome stays the
// 503-class reconcile path — never conflated into one status.
func TestTalkNotePathDistinguishesStaleFromUnknown(t *testing.T) {
	conflict := fmt.Errorf("问题已更新或已处理，请刷新后以最新问题为准: %w", protocol.ErrReplyConflict)
	t.Run("stale wait identity refuses as 409 without a write", func(t *testing.T) {
		desk := newMockDesk()
		desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "blocked"})
		desk.commentErr = conflict
		e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
		_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Issue: "12", Text: "留言",
			RequestID: "note-1", ExpectedWaitID: wsp("ask-old")})
		if got := phaseStatus(t, err); got != 409 {
			t.Fatalf("stale wait on note: status %d, err %v", got, err)
		}
		if len(desk.comments) != 0 {
			t.Fatalf("a refused note must not be written: %+v", desk.comments)
		}
	})
	t.Run("unknown outcome keeps the reconcile path", func(t *testing.T) {
		desk := newMockDesk()
		desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "blocked"})
		desk.commentErr = fmt.Errorf("写入结果未确认: %w", protocol.ErrReplyUnknown)
		e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
		_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Issue: "12", Text: "留言",
			RequestID: "note-2", ExpectedWaitID: wsp("ask-1")})
		if got := phaseStatus(t, err); got == 409 {
			t.Fatalf("an unknown outcome must not be reported as a stale conflict: %v", err)
		}
	})
}

func wsp(s string) *string { return &s }

// prepareRecord settles the conversation identity before any ticket
// reference is read (#953): an unknown, foreign-owner or foreign-project
// conversation is refused with the talk path's own wording, so a request
// that cannot continue never reads the desk — proven by an unknown ticket
// reference that must surface the identity failure, not the ticket 404.
func TestTalkRecordRefusesForeignConversationBeforeDeskRead(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "available"})
	e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
	first, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "需求"})
	if err != nil {
		t.Fatalf("seed talk: %v", err)
	}
	// An unknown ticket reference would 404 on the desk; the identity
	// failure must win instead, proving the desk was never consulted.
	unknownTicket := protocol.TicketRecordRef{IssueID: "999", CommentID: "demo/999/1"}
	t.Run("unknown conversation id", func(t *testing.T) {
		_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: "nope", Text: "问", Record: &unknownTicket})
		if got := phaseStatus(t, err); got != 403 || !strings.Contains(err.Error(), "会话不存在") || strings.Contains(err.Error(), "#999") {
			t.Fatalf("unknown conversation: status %d err %v", got, err)
		}
	})
	t.Run("foreign owner", func(t *testing.T) {
		_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "bob", ConversationID: first.ConversationID, Text: "问", Record: &unknownTicket})
		if got := phaseStatus(t, err); got != 403 || !strings.Contains(err.Error(), "会话不存在") || strings.Contains(err.Error(), "#999") {
			t.Fatalf("foreign owner: status %d err %v", got, err)
		}
	})
	t.Run("foreign project", func(t *testing.T) {
		_, err := e.Talk(context.Background(), TalkInput{Project: "demo2", User: "alice", ConversationID: first.ConversationID, Text: "问", Record: &unknownTicket})
		if got := phaseStatus(t, err); got != 403 || !strings.Contains(err.Error(), "其他项目") || strings.Contains(err.Error(), "#999") {
			t.Fatalf("foreign project: status %d err %v", got, err)
		}
	})
	// Nothing was written and no conversation captured the foreign round.
	if len(desk.comments) != 0 {
		t.Fatalf("refused rounds must not write the desk: %+v", desk.comments)
	}
	e.mu.Lock()
	for _, conv := range e.st.st.Convs {
		if conv.hasIssue("999") {
			e.mu.Unlock()
			t.Fatalf("refused record must not link ticket 999")
		}
	}
	e.mu.Unlock()
}

// The todo locator resolves through the desk's open items: the matched
// item must belong to the already validated issue, so a todo_id naming
// another ticket is never quoted as this ticket's record (#953).
func TestTalkRecordTodoMustMatchReferencedIssue(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "12"}, Status: "available", Detail: "工单 12 的待办"})
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "99"}, Status: "blocked", Detail: "工单 99 的待办"})
	e, _ := stubStreamEngine(t, desk, talkRefStream(t), "")
	mismatch := protocol.TicketRecordRef{IssueID: "12", TodoID: "99"}
	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "问", Record: &mismatch})
	if got := phaseStatus(t, err); got != 404 || !strings.Contains(err.Error(), "同一事项") || strings.Contains(err.Error(), "工单 99 的待办") {
		t.Fatalf("todo from another ticket: status %d err %v", got, err)
	}
	// The same ticket's own todo still quotes normally.
	own := protocol.TicketRecordRef{IssueID: "12", TodoID: "12"}
	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", Text: "问", Record: &own})
	if err != nil {
		t.Fatalf("own todo record: %v", err)
	}
	e.mu.Lock()
	var user message
	for _, m := range e.st.st.Convs[turn.ConversationID].Messages {
		if m.Role == "user" {
			user = m
		}
	}
	e.mu.Unlock()
	if !strings.Contains(user.Text, "工单 12 的待办") {
		t.Fatalf("own todo quote missing: %q", user.Text)
	}
}
