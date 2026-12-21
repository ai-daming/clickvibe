package connector

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// StartDevelopment runs the explicitly authorized contract round behind a
// current, valid「开始开发」button. The token binds the authorization to one
// discussion round: any later user message invalidates it, and a token that
// no longer matches the conversation is expired. Creation itself reuses the
// existing create chain, so a repeat click, a replayed callback or an
// uncertain write never creates a second issue — it waits, returns the bound
// issue, or resumes the journalled operation.
func (e *Engine) StartDevelopment(ctx context.Context, user, id, round string) (Turn, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[id]
	if c == nil || c.User != user {
		return Turn{}, failStatus(403, "start", "会话不存在或当前用户无权操作")
	}
	if done := c.confirming; done != nil {
		// A concurrent click (double click, callback replay) waits for the
		// in-flight round instead of starting a second one.
		e.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		e.mu.Lock()
	}
	if c.IssueID != "" {
		return Turn{ConversationID: c.ID, Reply: "本会话已创建 Issue #" + c.IssueID + "，请在工单中继续，无需重复开工。"}, nil
	}
	if round == "" || round != c.DevRound {
		return Turn{}, failStatus(409, "start", "「开始开发」入口已过期，请继续发送消息后重新获取")
	}
	if c.busy {
		return Turn{}, busy
	}
	if e.cfg.Intake.URL == "" {
		return Turn{}, disabled
	}
	c.confirming = make(chan struct{})
	c.busy = true
	defer func() { close(c.confirming); c.confirming = nil; c.busy = false }()
	var turn Turn
	var err error
	if c.Pending != nil {
		// A previous click already journalled a create whose outcome is
		// unknown: settle it instead of starting a new round.
		turn, err = e.resumeLocked(ctx, c)
	} else {
		q := dialog.Request{Start: true}
		q.Messages = c.Messages[max(0, len(c.Messages)-21):]
		turn, err = e.roundLocked(ctx, c, q)
	}
	if err != nil {
		// The token stays valid so a failed or uncertain round can be
		// retried; the resume above settles an uncertain create.
		return turn, err
	}
	// The click consumed the authorization; the conversation is now bound
	// (or carries a confirmable draft from the duplicate path).
	c.DevRound = ""
	c.UpdatedAt = e.st.now()
	role := "assistant"
	if turn.Item != nil {
		role = "server"
	}
	c.Messages = append(c.Messages, message{Role: role, At: c.UpdatedAt, Text: turn.Reply})
	trimMessages(c)
	return turn, e.st.save()
}
