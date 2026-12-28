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
func (e *Engine) StartDevelopment(ctx context.Context, user, id, round, card string) (Turn, error) {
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
	if round == "" || round != c.DevRound {
		err := failStatus(409, "start", "「开始开发」入口已过期，请继续发送消息后重新获取")
		e.recordRefusalLocked(c, "start", c.Confirmable, round, "expired", err)
		_ = e.saveLocked()
		return Turn{}, err
	}
	// The card the user clicked travels on this one verified start request:
	// it is recorded only after the round token was checked, under the
	// engine lock, by the single StartDevelopment that owns this round. No
	// shared staging writable by an unauthenticated callback selection, so
	// a concurrent click on another card can never redirect the claim
	// (#954). It is consumed at bind time (createGuarded) and cleared on
	// every outcome below.
	if c.busy {
		e.recordRefusalLocked(c, "start", c.Confirmable, round, "busy", busy)
		_ = e.saveLocked()
		return Turn{}, busy
	}
	// #957: an active, non-paused multi-item scope bound to this token
	// executes through the shared durable Desk chain (one appended start
	// group per start) instead of the single-item create round. The token
	// is verified above, so the scope here is exactly the authorized one.
	if scopeExecutableLocked(c) && round == c.ActiveScope.Round {
		c.busy = true
		turn, err := e.startScope(ctx, c, user)
		c.busy = false
		if err != nil {
			// The token stays valid so a failed or interrupted start can be
			// retried; the retry resumes the running group by facts.
			e.recordRefusalLocked(c, "start", c.Confirmable, round, "failed", err)
			_ = e.saveLocked()
			return turn, err
		}
		if g := latestStartGroup(c.StartGroups); g != nil && g.Phase == RoundDone {
			// A fully executed start consumes the authorization; a partially
			// interrupted one keeps the token for the resume click.
			c.DevRound = ""
		}
		c.UpdatedAt = e.st.now()
		e.appendMessageLocked(c, message{Role: "assistant", At: c.UpdatedAt, Text: turn.Reply})
		trimMessages(c)
		return turn, e.saveLocked()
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
	c.progressStartPend = card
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
	// #954: the create path (createGuarded) already claimed the created
	// issue's progress slot for the clicked card inside the same critical
	// section that bound the issue — before the binding ever became visible
	// to a racing Server.started / snapshot onProgress. What remains here is
	// the reuse path (a duplicate round that adopts an existing issue never
	// runs createGuarded) and the unconditional clear of any unconsumed
	// staging, so a later non-start create can never inherit a stale card.
	// A slot that is already reserved is left untouched.
	pend := c.progressStartPend
	c.progressStartPend = ""
	if turn.Item != nil {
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
