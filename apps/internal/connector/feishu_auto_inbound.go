package connector

// #1144: a message posted inside an issue's dedicated Feishu auto topic
// (conv.Auto && conv.IssueID != "", bot-owned and project-matched) is the
// user talking to that issue's execution team. It goes straight to the
// Server desk as one issue comment — never into Intake, never into a
// demand session, draft or issue-creation flow. Ordinary and historical
// demand topics (including topics that once produced an issue and keep
// only the weak association) keep routing to Intake unchanged: they fail
// the Auto check here and TalkByFeishu handles them.

import (
	"context"
	"errors"
	"strings"
)

// autoTopicBinding resolves the conversation owning the dedicated auto
// topic addressed by (chat, root), through the persisted, bot-owned
// bindings only. The match is exact: chat, root, the configured bot and
// the configured project must all be the persisted record's own values.
// It never consults the per-user conversation index: an old user binding
// in the same chat (even one carrying a weak issue association) must not
// shadow the dedicated topic or answer for it. A conversation that merely
// carries an issue association (an ordinary or historical demand topic) is
// never returned.
func (e *Engine) autoTopicBinding(chat, root string) *conversation {
	if chat == "" || root == "" {
		return nil
	}
	for _, c := range e.st.st.Convs {
		if c.Kind == "feishu" && c.Auto && c.IssueID != "" && e.fsBotMatch(c) &&
			c.Project == e.cfg.Feishu.Project && c.Chat == chat && c.Root == root {
			return c
		}
	}
	return nil
}

// TalkByFeishuIssue delivers one message posted in the issue's dedicated
// auto topic as a single desk comment, reusing the bound-turn machinery:
// the same send ledger, unknown-outcome reconciliation and attachment
// carrier as the Web issue page. The Feishu message id is the comment's
// idempotency key, so a replayed event of the same message never writes a
// second comment, and an unknown desk receipt is verified against the
// discussion before any rewrite. A failed or unconfirmed write surfaces a
// bounded, redacted failure to the topic — it never falls back to Intake
// and never reports success.
func (e *Engine) TalkByFeishuIssue(ctx context.Context, ref FeishuRef, user, text string, atts ...Attachment) (Turn, error) {
	if err := validateConversationInput(e.cfg.Feishu.Project, text, atts); err != nil {
		return Turn{}, failStatus(400, "input", "%v", err)
	}
	e.mu.Lock()
	conv := e.autoTopicBinding(ref.Chat, ref.Root)
	if conv == nil {
		e.mu.Unlock()
		return Turn{}, failStatus(403, "query", "当前话题不是归属本应用的工单专属干活话题")
	}
	if err := e.st.restoreConv(conv); err != nil {
		e.mu.Unlock()
		return Turn{}, err
	}
	reqID := ""
	if ref.MsgID != "" {
		reqID = "feishu-" + ref.MsgID
	}
	if strings.TrimSpace(text) == "" && len(atts) > 0 {
		text = "[附件]"
	}
	turn, err := e.boundTurnLocked(ctx, conv, reqID, text, atts, nil, nil)
	if err != nil {
		// The send-outcome guidance is channel state, not desk state: the
		// Web wording quotes the request_id retry rule, which means nothing
		// to a Feishu topic. The classified outcome re-renders here. The
		// guidance leads and the bounded cause trails: the final topic notice
		// applies one 300-rune clip to the whole line, so a cause embedded
		// before the guidance would cut the verify-before-resend instructions
		// off exactly when they matter most (a long desk read failure).
		var so *sendOutcomeError
		if errors.As(err, &so) {
			if so.verifiedMissing {
				err = failStatus(502, "comment", "评论已确认未写入工单，可原样重发。原因：%s", so.cause)
			} else {
				err = failStatus(503, "talk", "发送处理失败，结果未知。请先核对同一工单的评论，或请执行团队确认是否已送达；确认没有送达后再重发，确认前请勿重发以免重复。原因：%s", so.cause)
			}
		}
	}
	return turn, err
}
