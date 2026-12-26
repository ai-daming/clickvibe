package connector

import (
	"context"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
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
	if c.IssueID != "" && !e.discussionEnabled(c.Kind) {
		return Turn{ConversationID: c.ID, Reply: "本会话已创建 Issue #" + c.IssueID + "，请在工单中继续，无需重复开工。"}, nil
	}
	if round == "" || round != c.DevRound {
		err := failStatus(409, "start", "「开始开发」入口已过期，请继续发送消息后重新获取")
		e.recordRefusalLocked(c, "start", c.Confirmable, round, "expired", err)
		_ = e.saveLocked()
		return Turn{}, err
	}
	if c.busy {
		e.recordRefusalLocked(c, "start", c.Confirmable, round, "busy", busy)
		_ = e.saveLocked()
		return Turn{}, busy
	}
	if e.cfg.Intake.URL == "" {
		e.recordRefusalLocked(c, "start", c.Confirmable, round, "disabled", disabled)
		_ = e.saveLocked()
		return Turn{}, disabled
	}
	c.confirming = make(chan struct{})
	c.busy = true
	defer func() { close(c.confirming); c.confirming = nil; c.busy = false }()
	version := c.Confirmable
	seq := e.enqueueDecisionFactLocked(c, "start:"+round+":authorized", protocol.IntakeDecision{
		Action: "start", Actor: user, DraftVersion: version, RequestID: round, Outcome: "authorized",
	}, time.Time{})
	_ = e.saveLocked()
	var turn Turn
	var err error
	if c.Pending != nil {
		// A previous click already journalled a create whose outcome is
		// unknown: settle it instead of starting a new round.
		turn, err = e.resumeLocked(ctx, c)
	} else {
		// The click itself is the current event: no message in the window is
		// the user's fresh utterance, even when the last one is the assistant's
		// own suggestion that the button came with.
		q := dialog.Request{Start: true, Trigger: dialog.Trigger{Kind: dialog.TriggerStart}, ArchiveSeq: seq}
		q.Messages = c.Messages[max(0, len(c.Messages)-21):]
		turn, err = e.roundLocked(ctx, c, q, 0)
	}
	// #954: claim the created issue's progress slot for the clicked「开始开发」
	// card while still inside this critical section. The Server's
	// Server.started / snapshot path calls onProgress(started=true) the
	// moment the lock releases; claiming here means it always finds the
	// slot taken and PATCHes the clicked card instead of POSTing a second
	// card into the original topic. progressStartPend is cleared on every
	// outcome; the hold (if any) is closed by the callback's
	// settleProgressHold once its display patch has settled.
	pend := c.progressStartPend
	c.progressStartPend = ""
	if err == nil && turn.Item != nil {
		e.claimStartProgressLocked(c, turn.Item.Issue.ID, pend)
	}
	if err != nil {
		e.recordRefusalLocked(c, "start", version, round, "failed", err)
		_ = e.saveLocked()
		// The token stays valid so a failed or uncertain round can be
		// retried; the resume above settles an uncertain create.
		return turn, err
	}
	if turn.Item != nil {
		e.enqueueDecisionFactLocked(c, "start:"+round+":result", protocol.IntakeDecision{
			Action: "start", Actor: user, DraftVersion: version, Issue: turn.Item.Issue.ID,
			RequestID: round, Outcome: "created",
		}, e.st.now())
	} else if turn.Draft != nil {
		e.enqueueDecisionFactLocked(c, "start:"+round+":result", protocol.IntakeDecision{
			Action: "start", Actor: user, DraftVersion: turn.Draft.Version,
			RequestID: round, Outcome: "pending",
		}, e.st.now())
	}
	// The click consumed the authorization; the conversation is now bound
	// (or carries a confirmable draft from the duplicate path).
	c.DevRound = ""
	c.UpdatedAt = e.st.now()
	role := "assistant"
	if turn.Item != nil {
		role = "server"
	}
	e.appendMessageLocked(c, message{Role: role, At: c.UpdatedAt, Text: turn.Reply})
	trimMessages(c)
	return turn, e.saveLocked()
}
