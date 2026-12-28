package connector

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/intakeapi"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// lostCommentDesk records the comment (the desk write may still have
// landed) and then loses the receipt, simulating an unknown outcome whose
// reconciliation must read the desk facts.
type lostCommentDesk struct {
	*mockDesk
	commentReceiptLost bool
	writes             int
}

func (d *lostCommentDesk) Comment(ctx context.Context, project, issue string, c protocol.Comment) error {
	d.writes++
	err := d.mockDesk.Comment(ctx, project, issue, c)
	if err == nil && d.commentReceiptLost {
		return errors.New("connection reset while awaiting comment receipt")
	}
	return err
}

func (d *lostCommentDesk) userComments(project, issue string) []protocol.Comment {
	cs, _ := d.mockDesk.Comments(context.Background(), project, issue)
	var out []protocol.Comment
	for _, c := range cs {
		if c.Role == "user" {
			out = append(out, c)
		}
	}
	return out
}

// relayEngine builds a streaming engine whose Intake round returns
// *resp (read at round time, so tests bind the real created issue ID
// first), with alice's conversation already associated with the issue
// created by the explicit create path.
func relayEngine(t *testing.T, desk protocol.Desk, resp *dialog.Response) (*Engine, string, *lostCommentDesk, string) {
	t.Helper()
	ld, ok := desk.(*lostCommentDesk)
	if !ok {
		ld = &lostCommentDesk{mockDesk: desk.(*mockDesk)}
	}
	cfg := Config{
		DataDir:  "",
		Token:    "intake-test-only",
		Registry: intakeapi.NewRegistry("intake-test-only"),
		Intake:   Endpoint{URL: "http://connector-test.invalid", Timeout: 5},
	}
	cfg.streamFn = func(_ context.Context, _ dialog.Request, _ func(string, string)) (dialog.Response, error) {
		return *resp, nil
	}
	cfg.Feishu = FeishuConfig{AppID: "cli_a", AppSecret: "s3cret", VerificationToken: "sup3rsecret", Project: "demo", AllowedUsers: []string{"ou_a"}, Approvers: []string{"ou_app"}}
	e, err := newEngine(ld, cfg)
	if err != nil {
		t.Fatalf("newEngine: %v", err)
	}
	issue, err := e.directCreate(context.Background(), "demo", "上传格式扩展", "支持 HEIC 上传", "alice")
	if err != nil {
		t.Fatalf("directCreate: %v", err)
	}
	var convID string
	for _, v := range e.Conversations("alice") {
		if v.IssueID == issue.ID {
			convID = v.ID
		}
	}
	if convID == "" {
		t.Fatalf("no bound conversation for %s", issue.ID)
	}
	return e, convID, ld, issue.ID
}

// noteResp builds the round response relaying text to the given issue.
func noteResp(issue, text string) *dialog.Response {
	return &dialog.Response{Note: &dialog.RelayNote{Issue: issue, Text: text}}
}

const relayText = "上传还需要支持 HEIC 格式"

// 询价零评论：普通提问轮次不产生任何工单评论。
func TestRelayPlainQuestionZeroComments(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "1001", Title: "t"}})
	resp := &dialog.Response{Question: "该工单当前状态为进行中。"}
	e, convID, ld, issueID := relayEngine(t, desk, resp)
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: convID, Text: "这个工单现在什么状态？"}); err != nil {
		t.Fatalf("Talk: %v", err)
	}
	if cs := ld.userComments("demo", issueID); len(cs) != 0 {
		t.Fatalf("plain question wrote %d comments, want 0", len(cs))
	}
}

// 明确转交：只发送用户指定的内容，请求 id 带受控转交标记，不附带任何
// 待办答复凭据；会话里留下已送达回执。
func TestRelayExplicitHandoffSendsOnlySpecifiedContent(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "1001", Title: "t"}})
	resp := &dialog.Response{}
	e, convID, ld, issueID := relayEngine(t, desk, resp)
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}

	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: convID, Text: "顺便告诉团队，" + relayText})
	if err != nil {
		t.Fatalf("Talk: %v", err)
	}
	if !strings.Contains(turn.Reply, "转交") {
		t.Fatalf("reply missing relay receipt: %q", turn.Reply)
	}
	cs := ld.userComments("demo", issueID)
	if len(cs) != 1 {
		t.Fatalf("got %d user comments, want exactly 1", len(cs))
	}
	c := cs[0]
	if c.Text != relayText {
		t.Fatalf("comment text %q, want exactly the specified content", c.Text)
	}
	if !strings.HasPrefix(c.RequestID, noteRequestIDPrefix) {
		t.Fatalf("comment request id %q lacks relay marker", c.RequestID)
	}
	if c.QuestionID != "" || c.ExpectedWaitID != nil || len(c.Options) > 0 {
		t.Fatalf("relay comment carries todo reply credentials: %+v", c)
	}
	view, err := e.Conversation("alice", convID)
	if err != nil {
		t.Fatalf("Conversation: %v", err)
	}
	last := view.Messages[len(view.Messages)-1]
	if last.Role != "assistant" || !strings.Contains(last.Text, "转交") {
		t.Fatalf("missing receipt message: %+v", last)
	}
}

// 事件级幂等：同一发送事件重放只消费自己的精确回执，零重复写入；
// 之后独立的同文请求是新事件，正常发送。
func relayNoteCall(t *testing.T, e *Engine, convID, triggerID string, n *dialog.RelayNote) (string, error) {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.relayNote(context.Background(), e.st.st.Convs[convID], triggerID, n)
}

func TestRelayEventReplayZeroDuplicate(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "i1", Title: "t"}})
	resp := &dialog.Response{}
	e, convID, ld, issueID := relayEngine(t, desk, resp)
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}
	n := resp.Note
	if _, err := relayNoteCall(t, e, convID, "msg-1", n); err != nil {
		t.Fatalf("first relay: %v", err)
	}
	if ld.writes != 1 {
		t.Fatalf("first event wrote %d comments, want 1", ld.writes)
	}
	// 同一事件重放：不凭文本判定，只消费本事件的已确认回执。
	replay, err := relayNoteCall(t, e, convID, "msg-1", n)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !strings.Contains(replay, "未重复发送") {
		t.Fatalf("replay receipt should report no resend: %q", replay)
	}
	if ld.writes != 1 {
		t.Fatalf("replay wrote again: %d comments", ld.writes)
	}
}

func TestRelayIndependentSameTextSendsAgain(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "i1", Title: "t"}})
	resp := &dialog.Response{}
	e, convID, ld, issueID := relayEngine(t, desk, resp)
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}
	n := resp.Note
	if _, err := relayNoteCall(t, e, convID, "msg-1", n); err != nil {
		t.Fatalf("first relay: %v", err)
	}
	// 新消息里的独立同文请求：新事件，正常发送第二条。
	if _, err := relayNoteCall(t, e, convID, "msg-2", n); err != nil {
		t.Fatalf("independent relay: %v", err)
	}
	if ld.writes != 2 {
		t.Fatalf("independent events wrote %d comments, want 2", ld.writes)
	}
}

// 回执丢失后的同事件重试：未核对到本事件回执时，以同一请求标识重写，
// 两次写入的 request id 一致，工单侧仍可据此去重。
func TestRelayRetryAfterUnknownUsesSameRequestID(t *testing.T) {
	desk := newMockDesk()
	desk.commentErr = errors.New("post refused: token s3cret leaked")
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "i1", Title: "t"}})
	resp := &dialog.Response{}
	e, convID, _, issueID := relayEngine(t, desk, resp)
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}
	if _, err := relayNoteCall(t, e, convID, "msg-1", resp.Note); err == nil {
		t.Fatalf("expected unknown-outcome error on first attempt")
	}
	// 恢复后同一事件重试：同一请求标识写入。
	fixed := newMockDesk()
	fixed.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: issueID, Title: "t"}})
	e.mu.Lock()
	e.desk = fixed
	e.mu.Unlock()
	if _, err := relayNoteCall(t, e, convID, "msg-1", resp.Note); err != nil {
		t.Fatalf("retry: %v", err)
	}
	_, round := noteRound("alice", "demo", issueID, "msg-1")
	cs, _ := fixed.Comments(context.Background(), "demo", issueID)
	if len(cs) != 1 || cs[0].RequestID != round {
		t.Fatalf("retry should write once under %s, got %+v", round, cs)
	}
}

// 回执丢失但对账可见：评论已送达，报告成功且不重发。
func TestRelayLostReceiptVerifiedByDesk(t *testing.T) {
	desk := &lostCommentDesk{mockDesk: newMockDesk(), commentReceiptLost: true}
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "1001", Title: "t"}})
	resp := &dialog.Response{}
	e, convID, ld, issueID := relayEngine(t, desk, resp)
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}

	turn, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: convID, Text: relayText})
	if err != nil {
		t.Fatalf("Talk: %v", err)
	}
	if !strings.Contains(turn.Reply, "转交") {
		t.Fatalf("reply missing success receipt: %q", turn.Reply)
	}
	if ld.writes != 1 {
		t.Fatalf("desk saw %d comment writes, want exactly 1", ld.writes)
	}
}

// 回执丢失且对账不可见：结果不明，返回有界脱敏 503，不盲目重发。
func TestRelayUnknownOutcomeKeepsInputAndFails503(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "1001", Title: "t"}})
	desk.commentErr = errors.New("post refused: token s3cret leaked")
	resp := &dialog.Response{}
	e, convID, ld, issueID := relayEngine(t, desk, resp)
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}

	_, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: convID, Text: relayText})
	if err == nil {
		t.Fatalf("expected 503 unknown-outcome error")
	}
	var pe *dialog.PhaseError
	if !errors.As(err, &pe) || pe.Status != 503 || pe.Phase() != "转交" {
		t.Fatalf("expected 503 relay phase error, got %v", err)
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("error leaks secret: %v", err)
	}
	if ld.userComments("demo", "1001") != nil {
		t.Fatalf("unknown outcome must not leave a half-recorded second write")
	}
	// 输入保留：用户消息仍在会话历史里，可稍后重试对账。
	view, err := e.Conversation("alice", convID)
	if err != nil {
		t.Fatalf("Conversation: %v", err)
	}
	found := false
	for _, m := range view.Messages {
		if m.Role == "user" && strings.Contains(m.Text, relayText) {
			found = true
		}
	}
	if !found {
		t.Fatalf("user input not retained in conversation")
	}
}

// 同一请求标识在工单上已对应不同内容：明确冲突的回执必须保留 409 判定
// 并给出可理解提示，不得降级为「暂时无法核对」的 503，且零新增写入。
func TestRelayConflictReceiptRefusedWithoutWrite(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "i1", Title: "t"}})
	resp := &dialog.Response{}
	e, convID, ld, issueID := relayEngine(t, desk, resp)
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}
	_, round := noteRound("alice", "demo", issueID, "msg-1")
	// 工单上已有同 request id、不同内容的用户评论：明确冲突。
	if err := desk.Comment(context.Background(), "demo", issueID, protocol.Comment{Role: "user", RequestID: round, Text: "早已写下的另一段内容"}); err != nil {
		t.Fatalf("seed conflicting comment: %v", err)
	}
	desk.commentErr = errors.New("post refused: token s3cret leaked")
	before := len(ld.userComments("demo", issueID))

	_, err := relayNoteCall(t, e, convID, "msg-1", resp.Note)
	if err == nil {
		t.Fatalf("expected conflict refusal")
	}
	var pe *dialog.PhaseError
	if !errors.As(err, &pe) || pe.Status != 409 || pe.Phase() != "转交" {
		t.Fatalf("expected 409 relay conflict, got %v", err)
	}
	if !strings.Contains(err.Error(), "明确冲突") {
		t.Fatalf("conflict message must be explicit: %q", err.Error())
	}
	if got := len(ld.userComments("demo", issueID)); got != before {
		t.Fatalf("conflict refusal must not write, before=%d after=%d", before, got)
	}
}

// 多条同内容未核对转交记录：同一发送尝试已竞态两次，拒绝猜测，不新增
// 写入也不武装第三条待核对记录，提示先在工单上核对。
func TestRelayAmbiguousPendingCandidatesRefuseWithoutWrite(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "i1", Title: "t"}})
	resp := &dialog.Response{}
	e, convID, ld, issueID := relayEngine(t, desk, resp)
	fp := sendFingerprint(relayText, nil)
	// Two unresolved pending records of the same content to the same issue
	// from this conversation: the raced send attempt.
	e.mu.Lock()
	_, r1 := noteRound("alice", "demo", issueID, "race-a")
	_, r2 := noteRound("alice", "demo", issueID, "race-b")
	e.st.st.Sends["k-a"] = sendRecord{Fingerprint: fp, Status: sendPending, ConvID: convID, Round: r1, Issue: issueID}
	e.st.st.Sends["k-b"] = sendRecord{Fingerprint: fp, Status: sendPending, ConvID: convID, Round: r2, Issue: issueID}
	e.mu.Unlock()
	resp.Note = &dialog.RelayNote{Issue: issueID, Text: relayText}
	_, err := relayNoteCall(t, e, convID, "msg-fresh", resp.Note)
	var pe *dialog.PhaseError
	if err == nil || !errors.As(err, &pe) || pe.Status != 409 {
		t.Fatalf("expected 409 ambiguity refusal, got %v", err)
	}
	if !strings.Contains(err.Error(), "核对") || !strings.Contains(err.Error(), "未新增写入") {
		t.Fatalf("refusal must tell the user to verify first: %v", err)
	}
	if ld.writes != 0 {
		t.Fatalf("ambiguous candidates must not write, got %d comment writes", ld.writes)
	}
	e.mu.Lock()
	count := 0
	for _, r := range e.st.st.Sends {
		if r.Status == sendPending && strings.HasPrefix(r.Round, noteRequestIDPrefix) {
			count++
		}
	}
	e.mu.Unlock()
	if count != 2 {
		t.Fatalf("refusal must not arm a third pending record, got %d", count)
	}
	cs := ld.userComments("demo", issueID)
	if len(cs) != 0 {
		t.Fatalf("refusal must leave the desk untouched, got %+v", cs)
	}
}

// 目标不在会话关联内：拒绝且零写入（权限拒绝路径）。
func TestRelayTargetOutsideAssociationRefused(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "1001", Title: "t"}})
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "2002", Title: "other"}})
	resp := &dialog.Response{}
	e, convID, ld, _ := relayEngine(t, desk, resp)
	other, err := e.desk.Create(context.Background(), "demo", "其他工单", "不关联", "other-1")
	if err != nil {
		t.Fatalf("Create other: %v", err)
	}
	resp.Note = &dialog.RelayNote{Issue: other.ID, Text: relayText}
	_, err = e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: convID, Text: relayText})
	var pe *dialog.PhaseError
	if err == nil || !errors.As(err, &pe) || pe.Status != 403 {
		t.Fatalf("expected 403 authority refusal, got %v", err)
	}
	if cs := ld.userComments("demo", other.ID); len(cs) != 0 {
		t.Fatalf("refused relay wrote %d comments", len(cs))
	}
}

// 关联工单续问：明确答复选方案 B 的普通答复轮次零评论（对照场景）。
func TestRelayExplicitAnswerBZeroComments(t *testing.T) {
	desk := newMockDesk()
	desk.addItem("demo", protocol.Item{Project: "demo", Issue: protocol.Issue{ID: "1001", Title: "t"}})
	resp := &dialog.Response{Question: "好的，已按方案 B 记录。"}
	e, convID, ld, issueID := relayEngine(t, desk, resp)
	if _, err := e.Talk(context.Background(), TalkInput{Project: "demo", User: "alice", ConversationID: convID, Text: "选方案 B"}); err != nil {
		t.Fatalf("Talk: %v", err)
	}
	if cs := ld.userComments("demo", issueID); len(cs) != 0 {
		t.Fatalf("explicit answer wrote %d comments, want 0", len(cs))
	}
}
