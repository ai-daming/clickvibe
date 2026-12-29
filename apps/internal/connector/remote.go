package connector

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/obs"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var unavailable = failStatus(503, "Intake", "需求讨论服务暂时不可用，请稍后再试")

// disabled is the discussion-disabled answer for explicit actions (confirm,
// start): nothing to keep, the action simply cannot run yet.
var disabled = failStatus(503, "Intake", "需求讨论未启用（讨论服务或模型未配置），暂时无法讨论；已有工单仍可查看和讨论")

// disabledKept is the discussion-disabled answer after the input was
// accepted and journalled: the client must treat the message as
// accepted history, never replay it as unsent input.
var disabledKept = failStatus(503, "discuss", "需求讨论未启用（讨论服务或模型未配置），暂时无法讨论；本条消息已保留在会话中，恢复后可继续。已有工单仍可查看和讨论")
var busy = failStatus(409, "talk", "会话正在处理上一条消息，请稍后再试")

func current(c *conversation) *draft {
	for i := range c.Drafts {
		if c.Drafts[i].Version == c.Confirmable {
			return &c.Drafts[i]
		}
	}
	return nil
}

// The Server journals the user turn before leaving its lock. The callback
// scope can only see this conversation's attachments, never a filesystem path.
// A message that lands while an analysis round is in flight is still the same
// session's authorized event: it is persisted (with its own request id, plus
// its attachments) before the in-flight round closes, which invalidates every
// derived result that round has not published yet. The caller then waits for
// that round and continues as its own round over the latest messages.
func (e *Engine) talkLocked(ctx context.Context, c *conversation, text string, files []Attachment, ride *recordRide, extMsgID string) (Turn, error) {
	defer e.mu.Unlock()
	if c.Pending != nil {
		// Only resume the already authorized, journalled operation (also after
		// a restart). Never make a private follow-up public during an
		// uncertain handoff. The message itself is still an accepted user
		// event: journal it durably (provenance, stable id, token invalidation)
		// before reconciling, so it is never silently lost. The resume reuses
		// c.Pending's own request id, so this never starts a second create.
		id, err := e.journalPendingFollowupLocked(ctx, c, text, files, ride)
		if err != nil {
			return Turn{}, err
		}
		if c.busy {
			// An in-flight round owns the reconciliation; this caller waits
			// behind it like any queued event. A click-driven resume
			// (Confirm/StartDevelopment) reconciles inside its own external
			// call without a round channel: there is nothing to wait behind,
			// so park on a nil channel never happens — return the truthful
			// busy response while the journalled message stays durable.
			for c.busy {
				done := c.roundDone
				if done == nil {
					return Turn{}, busy
				}
				e.mu.Unlock()
				select {
				case <-done:
				case <-ctx.Done():
				}
				e.mu.Lock()
				if ctx.Err() != nil {
					return Turn{}, failStatus(499, "talk", "本条消息已记录，本次等待被取消")
				}
			}
		}
		if c.Pending != nil {
			// The resume keeps c.Pending's original request id — the create is
			// never replayed under a fresh one and never becomes a comment —
			// and after the verified resolution the journalled message continues
			// as its own Intake round while it is still the latest accepted
			// event (startRoundLocked refuses a superseded trigger). A failed
			// resume reports the truthful 建单 phase with the input kept durable.
			resume, err := e.resumeLocked(ctx, c)
			if err != nil {
				return Turn{}, err
			}
			return e.continueJournalledLocked(ctx, c, resume, id)
		}
		// The authorized create bound the conversation (Pending is only ever
		// cleared together with a verified binding); the journalled follow-up
		// did not reach the desk and continues in the issue.
		return e.continueJournalledLocked(ctx, c, Turn{}, id)
	}
	if c.busy {
		var journalled string
		var err error
		if journalled, err = e.queueDuringRoundLocked(ctx, c, text, files, ride); err != nil {
			return Turn{}, err
		}
		// The event is durable. If the round we waited for ended with an
		// uncertain create, only that authorized operation may continue —
		// reconciled by its original request id, then the journalled message
		// continues as its own round on an opted-in channel (#952).
		if c.Pending != nil {
			resume, err := e.resumeLocked(ctx, c)
			if err != nil {
				return Turn{}, err
			}
			return e.continueJournalledLocked(ctx, c, resume, journalled)
		}
		text, files = "", nil
		return e.startRoundLocked(ctx, c, text, files, journalled, ride, extMsgID)
	}
	return e.startRoundLocked(ctx, c, text, files, "", ride, extMsgID)
}

// journalAcceptedEventLocked registers the round's materials and journals
// one accepted user event with the same durable facts as a queued message
// (stable id, token invalidation, reactivation). It is the shared write
// path for messages that must survive even when no round can run (#952:
// 讨论服务停用时保留输入). ride carries the validated ticket-record identity with its trusted spoken boundary
// (#953) so the journalled line keeps quoting the same record after a
// restart; existing callers without a record pass nil. Entered and returned
// with e.mu held.
func (e *Engine) journalAcceptedEventLocked(ctx context.Context, c *conversation, text string, files []Attachment, ride *recordRide) (string, error) {
	if err := e.registerMaterialsLocked(c.ID, files); err != nil {
		return "", err
	}
	if err := e.writeMaterialFiles(files); err != nil {
		return "", err
	}
	id := "q-" + rand.Text()
	now := e.st.now()
	c.Confirmable = 0
	// (#957) an ordinary follow-up under an active scope keeps the start
	// entry; anything else expires the token as before.
	expireStartTokenLocked(c)
	c.ArchivedAt = time.Time{}
	c.UpdatedAt = now
	for _, a := range files {
		e.enqueueAttachmentFactLocked(c, a, now)
	}
	e.appendMessageLocked(c, message{At: now, Role: "user", RequestID: id, Text: text, Attachments: files, Record: rideRef(ride), SpokenFrom: ride.spokenFrom()})
	trimMessages(c)
	if err := e.saveLocked(); err != nil {
		return "", err
	}
	return id, nil
}

// journalPendingFollowupLocked persists one message that arrived while an
// uncertain create (c.Pending) is outstanding, with the same durable facts as
// a queued message: materials, stable id, cleared Start token, and the
// validated record identity (#953). It never touches c.Pending or its
// request id. Entered and returned with e.mu held.
func (e *Engine) journalPendingFollowupLocked(ctx context.Context, c *conversation, text string, files []Attachment, ride *recordRide) (string, error) {
	if err := e.registerMaterialsLocked(c.ID, files); err != nil {
		return "", err
	}
	if err := e.writeMaterialFiles(files); err != nil {
		return "", err
	}
	id := "q-" + rand.Text()
	now := e.st.now()
	c.Confirmable = 0
	c.DevRound = ""
	c.ArchivedAt = time.Time{}
	c.UpdatedAt = now
	for _, a := range files {
		e.enqueueAttachmentFactLocked(c, a, now)
	}
	e.appendMessageLocked(c, message{At: now, Role: "user", RequestID: id, Text: text, Attachments: files, Record: rideRef(ride), SpokenFrom: ride.spokenFrom()})
	trimMessages(c)
	if err := e.saveLocked(); err != nil {
		return "", err
	}
	return id, nil
}

// continueJournalledLocked continues an already-journalled message through
// Intake after the outstanding create was resolved with its original request
// id (#952). The message is never appended again: it is already the durable
// latest accepted event, and startRoundLocked refuses a superseded trigger.
// The create receipt, when present, travels in the same reply as Intake's
// answer. With the discussion service unavailable the truthful kept-input
// phase is returned without a second journal write. Entered and returned
// with e.mu held.
func (e *Engine) continueJournalledLocked(ctx context.Context, c *conversation, receipt Turn, id string) (Turn, error) {
	if e.cfg.Intake.URL == "" {
		return Turn{}, disabledKept
	}
	turn, err := e.startRoundLocked(ctx, c, "", nil, id, nil, "")
	if err != nil {
		return Turn{}, err
	}
	if receipt.Reply != "" {
		turn.Reply = receipt.Reply + "\n" + turn.Reply
	}
	return turn, nil
}

// queueDuringRoundLocked persists one message that arrived while an analysis
// round is running: materials, event id and text all enter the same session
// before the round closes, so no derived readback can publish over it.
// Entered and returned with e.mu held; returns with the round closed.
func (e *Engine) queueDuringRoundLocked(ctx context.Context, c *conversation, text string, files []Attachment, ride *recordRide) (string, error) {
	if e.cfg.Intake.URL == "" {
		// 讨论服务停用时保留输入：消息先登记落盘，之后恢复讨论时它就在历史里。
		if _, err := e.journalAcceptedEventLocked(ctx, c, text, files, ride); err != nil {
			return "", err
		}
		return "", busy
	}
	if err := e.registerMaterialsLocked(c.ID, files); err != nil {
		return "", err
	}
	if err := e.writeMaterialFiles(files); err != nil {
		return "", err
	}
	id := "q-" + rand.Text()
	now := e.st.now()
	c.Confirmable = 0
	// The accepted message invalidates the previous round's「开始开发」
	// button immediately, even while the round it was queued behind is still
	// running (for example a failing Start round whose token would otherwise
	// survive next to the newer correction).
	// (#957) an ordinary follow-up under an active scope keeps the entry.
	expireStartTokenLocked(c)
	c.ArchivedAt = time.Time{}
	c.UpdatedAt = now
	for _, a := range files {
		e.enqueueAttachmentFactLocked(c, a, now)
	}
	e.appendMessageLocked(c, message{At: now, Role: "user", RequestID: id, Text: text, Attachments: files, Record: rideRef(ride), SpokenFrom: ride.spokenFrom()})
	trimMessages(c)
	if err := e.saveLocked(); err != nil {
		return "", err
	}
	for {
		done := c.roundDone
		if done == nil {
			return "", busy // nothing is running to wait behind
		}
		e.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		e.mu.Lock()
		if ctx.Err() != nil {
			return "", failStatus(499, "talk", "本条消息已记录，本次等待被取消")
		}
		if !c.busy {
			return id, nil
		}
		// A previously queued message claimed the next round; keep waiting.
	}
}

// roundMessageWindow returns the recent history for one round, always
// including the explicit triggering message even when it lies before the
// ordinary 21-message window. Intake uses the trigger identity to find the
// current utterance and must never be forced to fall back to another message.
func roundMessageWindow(c *conversation, triggerID string) []message {
	start := max(0, len(c.Messages)-21)
	if triggerID != "" {
		for i := range c.Messages {
			if i >= start {
				break
			}
			if c.Messages[i].ID == triggerID {
				start = i
				break
			}
		}
	}
	return c.Messages[start:]
}

// startRoundLocked journals one user event (unless it was already journalled
// while queued behind a running round, id non-empty) and runs its round.
// Entered and returned with e.mu held; owns the busy flag.
func (e *Engine) startRoundLocked(ctx context.Context, c *conversation, text string, files []Attachment, id string, ride *recordRide, extMsgID string) (Turn, error) {
	if e.cfg.Intake.URL == "" {
		// 讨论服务停用时保留输入：消息先登记落盘，之后恢复讨论时它就在
		// 历史里，绝不丢失。已在排队时落过盘的消息（id 非空）不再重复追加。
		if id == "" {
			if _, err := e.journalAcceptedEventLocked(ctx, c, text, files, ride); err != nil {
				return Turn{}, err
			}
		}
		return Turn{}, disabledKept
	}
	if id == "" {
		if err := e.registerMaterialsLocked(c.ID, files); err != nil {
			return Turn{}, err
		}
		if err := e.writeMaterialFiles(files); err != nil {
			return Turn{}, err
		}
	} else {
		// A queued event that is no longer the conversation's latest accepted
		// event was superseded while it waited (several user messages can
		// journal behind one running round). It must not open a stale round:
		// no model call, authorization or derived output from its old words.
		// Only the newest accepted event continues; the superseded caller gets
		// the same expired result as any stale round.
		idx := -1
		for i := range c.Messages {
			if c.Messages[i].RequestID == id {
				idx = i
				break
			}
		}
		if idx < 0 || idx != len(c.Messages)-1 {
			return Turn{}, failStatus(409, "talk", "本轮结果已过期，已按最新的补充继续处理")
		}
	}
	c.busy = true
	defer func() { c.busy = false }()
	q := dialog.Request{Pending: current(c)}
	c.Confirmable = 0
	// Any new user message invalidates a previous round's「开始开发」
	// button before the round runs.
	// (#957) an ordinary follow-up under an active scope keeps the entry.
	expireStartTokenLocked(c)
	c.UpdatedAt = e.st.now()
	// 追加消息是真正的重新激活，归档标记随之清除；仅查看不清。
	c.ArchivedAt = time.Time{}
	// Derive both the trigger binding and the archive anchor from the same
	// accepted message that opens this round. A fresh message is appended
	// first (it becomes the tail); a queued message was already journalled
	// with its stable ID and sequence. Never pass the previous tail or zero
	// on the first turn.
	var triggerID string
	var triggerSeq int64
	if id == "" {
		for _, a := range files {
			e.enqueueAttachmentFactLocked(c, a, c.UpdatedAt)
		}
		msg := message{At: c.UpdatedAt, Role: "user", Text: text, Attachments: files, Record: rideRef(ride), SpokenFrom: ride.spokenFrom()}
		if extMsgID != "" {
			// A channel-delivered event identity (Feishu MsgID) is stable
			// across re-deliveries: adopt it instead of a fresh local id so
			// the trigger — and a relay's send identity — stays one event.
			msg.ID = extMsgID
		}
		appended := e.appendMessageLocked(c, msg)
		triggerID, triggerSeq = appended.ID, appended.Seq
		trimMessages(c)
	} else {
		trigger := &c.Messages[len(c.Messages)-1]
		triggerID, triggerSeq = trigger.ID, trigger.Seq
	}
	q.Trigger = dialog.Trigger{Kind: dialog.TriggerMessage, MessageID: triggerID}
	q.ArchiveSeq = triggerSeq
	if err := e.saveLocked(); err != nil {
		return Turn{}, err
	}
	q.Messages = roundMessageWindow(c, triggerID)
	turn, err := e.roundLocked(ctx, c, q, triggerSeq)
	if err != nil {
		return Turn{}, err
	}
	role, version := "assistant", 0
	if turn.Item != nil {
		role = "server"
	}
	if turn.Draft != nil {
		version = turn.Draft.Version
	}
	if turn.ReadyToDevelop {
		// Bind the button to exactly this round; the next user message
		// clears it again. A #957 scope round already minted and stored its
		// own token (ActiveScope.Round) inside roundLocked — it is kept.
		// A conversation whose multi-item scope exists but has no live token
		// (e.g. the start already completed) must not be resurrected by a
		// plain ready marker: the entry returns only through an explicitly
		// authorized round (#957).
		if c.DevRound == "" && c.ActiveScope == nil {
			c.DevRound = rand.Text()
		}
		turn.DevRound = c.DevRound
	}
	c.UpdatedAt = e.st.now()
	e.appendMessageLocked(c, message{Role: role, At: c.UpdatedAt, Text: turn.Reply, DraftVersion: version, Attachments: turn.Attachments})
	trimMessages(c)
	return turn, e.saveLocked()
}

func (e *Engine) Confirm(ctx context.Context, user, id string, version int, ack []string) (protocol.Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[id]
	if c == nil || c.User != user {
		return protocol.Issue{}, failStatus(403, "confirm", "会话不存在或当前用户无权操作")
	}
	if c.Kind == "feishu" && c.Bot != e.cfg.Feishu.AppID {
		return protocol.Issue{}, failStatus(403, "confirm", "会话归属未经本 Bot 配置证明，禁止确认")
	}
	if done := c.confirming; done != nil {
		e.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		e.mu.Lock()
	}
	if rec, ok := c.Confirms[version]; ok {
		return protocol.Issue{ID: rec.IssueID, URL: rec.URL, Title: rec.Title, Body: rec.Body}, nil
	}
	if c.busy {
		return protocol.Issue{}, busy
	}
	if err := e.st.restoreConv(c); err != nil {
		return protocol.Issue{}, err
	}
	d := current(c)
	if d == nil || d.Version != version {
		err := failStatus(409, "confirm", "草稿版本不存在或已过期")
		reqID := ""
		if d != nil {
			reqID = d.RequestID
		}
		e.recordRefusalLocked(c, "confirm", version, reqID, "rejected", err)
		_ = e.saveLocked()
		return protocol.Issue{}, err
	}
	// 关键附件未送达时不视为同意：飞书原话题里，草稿消息附带的标注图、
	// HTML 或文档必须逐件确认送达后，用户的确认才生效。没有任何投递
	// 事实的旧会话同样无法证明关键附件已送达，Confirm/Reuse 均拦下；
	// 无关键附件的旧版本保留既有放行行为。
	if name := undeliveredMaterial(c, version); name != "" {
		err := failStatus(409, "confirm", "关键附件 %s 尚未确认送达原话题，暂不能视为同意；请核对附件后再确认", name)
		e.recordRefusalLocked(c, "confirm", version, d.RequestID, "refused", err)
		_ = e.saveLocked()
		return protocol.Issue{}, err
	}

	c.confirming = make(chan struct{})
	c.busy = true
	defer func() { close(c.confirming); c.confirming = nil; c.busy = false }()
	var turn Turn
	var err error
	if c.Pending != nil {
		turn, err = e.resumeLocked(ctx, c)
	} else if e.cfg.Intake.URL == "" {
		err = disabled
	} else {
		seq := e.enqueueDecisionFactLocked(c, fmt.Sprintf("confirm:v%d:%s:request", version, d.RequestID), protocol.IntakeDecision{
			Action: "confirm", Actor: user, DraftVersion: version,
			RequestID: d.RequestID, Outcome: "requested",
		}, d.At)
		_ = e.saveLocked()
		turn, err = e.roundLocked(ctx, c, dialog.Request{Pending: d, Confirm: true, Ack: ack, ArchiveSeq: seq}, 0)
	}
	if err != nil {
		e.recordRefusalLocked(c, "confirm", version, d.RequestID, "failed", err)
		_ = e.saveLocked()
		return protocol.Issue{}, err
	}
	if turn.Item == nil {
		refuse := unavailable
		e.recordRefusalLocked(c, "confirm", version, d.RequestID, "refused", refuse)
		_ = e.saveLocked()
		return protocol.Issue{}, refuse
	}
	e.enqueueDecisionFactLocked(c, fmt.Sprintf("confirm:v%d:%s:result", version, d.RequestID), protocol.IntakeDecision{
		Action: "confirm", Actor: user, DraftVersion: version,
		Issue: turn.Item.Issue.ID, RequestID: d.RequestID, Outcome: "created",
	}, e.st.now())
	e.appendMessageLocked(c, message{Role: "server", At: e.st.now(), Text: turn.Reply})
	trimMessages(c)
	return turn.Item.Issue, e.saveLocked()
}

// Server.Create first checks the request receipt, then the host's marker
// before writing. A new model round could issue a new key for the same work.
func (e *Engine) resumeLocked(ctx context.Context, c *conversation) (Turn, error) {
	d := *c.Pending
	e.mu.Unlock()
	defer e.mu.Lock()
	issue, err := e.create(ctx, c, dialog.Request{Pending: &d, Confirm: true}, d.Title, d.Body, d.RequestID)
	if err != nil {
		if issue.ID != "" {
			// Known created issue with a failed binding persist (#954): the
			// caller must see the created item, not an empty turn.
			item := e.statusItem(ctx, c.Project, issue)
			return Turn{ConversationID: c.ID, Item: &item, Reply: item.Created()}, err
		}
		return Turn{}, err
	}
	item := e.statusItem(ctx, c.Project, issue)
	return Turn{ConversationID: c.ID, Item: &item, Reply: item.Created()}, nil
}

// A create may finish even if either HTTP response is lost. Persist both the
// request identity before dispatch and the verified binding before replying.
func (e *Engine) create(ctx context.Context, c *conversation, q dialog.Request, title, body, key string) (protocol.Issue, error) {
	return e.createGuarded(ctx, c, q, title, body, key, nil)
}

// createGuarded is create with an optional freshness predicate evaluated in
// the same e.mu critical section that validates the request and durably
// records the local write intent (draft/Pending). A correction accepted before
// this commit therefore refuses the create with zero external writes; once
// Pending is durable a later correction cannot undo the dispatched request,
// whose uncertain outcome is still reconciled by request ID.
func (e *Engine) createGuarded(ctx context.Context, c *conversation, q dialog.Request, title, body, key string, fresh func() bool) (protocol.Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if key == "" || validateIssueDraft(title, body) != nil {
		return protocol.Issue{}, unavailable
	}
	if fresh != nil && !fresh() {
		return protocol.Issue{}, unavailable
	}
	d := draft{Version: q.NextVersion, RequestID: key, Title: title, Body: body, At: e.st.now()}
	if q.Pending != nil && key == q.Pending.RequestID {
		d = *q.Pending
		if title != d.Title || body != d.Body {
			return protocol.Issue{}, unavailable
		}
	} else if q.Confirm {
		return protocol.Issue{}, unavailable
	}
	if c.Pending != nil && c.Pending.RequestID != key {
		return protocol.Issue{}, unavailable
	}
	previous := c.Pending
	prevCard := c.PendingStartCard
	e.putDraftLocked(c, d)
	c.Pending = &d
	// The journalled request keeps its clicked「开始开发」card attribution
	// (#954): the first journalled request for this conversation owns the
	// card, so a resume of the SAME request re-claims the original card at
	// bind time — even across a restart — while a card-less journal (Web or
	// legacy) keeps the empty value. Cleared together with Pending.
	if c.PendingStartCard == "" {
		c.PendingStartCard = c.progressStartPend
	}
	if previous == nil || previous.RequestID != key {
		e.enqueueDecisionFactLocked(c, "create:"+key+":request", protocol.IntakeDecision{
			Action: "create", Actor: c.User, DraftVersion: d.Version,
			RequestID: key, Outcome: "requested",
		}, d.At)
	}
	if err := e.saveLocked(); err != nil {
		c.Pending = previous
		c.PendingStartCard = prevCard
		return protocol.Issue{}, failStatus(503, "建单", "请求记录保存失败，尚未提交")
	}
	e.mu.Unlock()
	issue, err := e.desk.Create(ctx, c.Project, title, body, key)
	e.mu.Lock()
	if err != nil || issue.ID == "" {
		// The external outcome is unknown: record the stage and keep the
		// original request journal so a retry reconciles by request_id
		// instead of blindly creating a second Issue.
		e.enqueueDecisionFactLocked(c, "create:"+key+":write_unknown", protocol.IntakeDecision{
			Action: "create", Actor: c.User, DraftVersion: d.Version,
			RequestID: key, Outcome: "write_unknown",
			Text: "建单回执未确认，重试时按原请求核对",
		}, d.At)
		_ = e.saveLocked()
		return protocol.Issue{}, failStatus(503, "建单", "结果尚未确认，重试时将核对原请求 [已脱敏]")
	}
	c.ArchivedAt = time.Time{} // 绑定是真正的重新激活，归档标记随之清除
	c.UpdatedAt = e.st.now()
	// The first issue keeps the legacy binding fields; a create on an
	// already associated conversation appends one more association (#952).
	c.associateIssue(issue.ID, issue.URL, c.UpdatedAt)
	c.Pending = nil
	// 已建单：这份草稿的确认周期随建单结束，不再作为待确认草稿挂起，
	// 否则后续讨论轮会把已提交草稿当作待确认操作携带给 Intake（#952）。
	c.Confirmable = 0
	c.Confirms[d.Version] = confirmRecord{IssueID: issue.ID, URL: issue.URL, Title: issue.Title, Body: issue.Body, At: c.UpdatedAt}
	// #954: claim the clicked「开始开发」card's progress slot inside this same
	// critical section that first publishes the confirmed local binding —
	// before the association and the slot become visible together. A racing
	// Server.started / snapshot onProgress can therefore never observe a
	// bound issue with an empty slot and POST a second card into the topic,
	// however long the rest of the round (statusItem read, remaining save)
	// still runs after this lock is released. The claim persists with this
	// same saveLocked: a failed persist keeps the in-process claim (progress
	// still patches the clicked card) but leaves nothing durable, so a
	// restart falls back to the existing first-send path and the round
	// reports the known created issue with the persist failure.
	pend := c.PendingStartCard
	if pend == "" {
		pend = c.progressStartPend
	}
	c.PendingStartCard = ""
	c.progressStartPend = ""
	e.claimStartProgressLocked(c, issue.ID, pend)
	e.enqueueDecisionFactLocked(c, "create:"+key+":result", protocol.IntakeDecision{
		Action: "create", Actor: c.User, DraftVersion: d.Version,
		Issue: issue.ID, RequestID: key, Outcome: "created",
	}, c.UpdatedAt)
	// #958: the durable single-item start group joins the same critical
	// section and the same persist as the confirmed binding, keyed by the
	// request ID — an already-created receipt recovered through this very
	// function (resumeLocked) finds its group instead of appending a twin.
	appended := appendSingleStartGroupLocked(c, key, d.Title, issue.ID, false, c.DevRound, c.UpdatedAt)
	if err := e.saveLocked(); err != nil {
		if appended {
			dropSingleStartGroupLocked(c, key)
		}
		return issue, failStatus(503, "建单", "工单已创建，绑定保存失败，请核对工单")
	}
	// #958: the persisted group is itself a settle trigger — the classic
	// single-item round has no later decision event, so an already
	// desk-closed issue must settle in this pass, not only at the next
	// restart. The shared wake short-circuits and de-duplicates.
	if appended {
		e.settleOnGroupDone(c.ID)
	}
	return issue, nil
}

// putDraftLocked appends or replaces one draft version and enqueues its
// immutable archive fact before old versions may be trimmed.
func (e *Engine) putDraftLocked(c *conversation, d draft) {
	if d.Version == c.NextVersion {
		c.Drafts = append(c.Drafts, d)
		c.NextVersion++
		e.enqueueDraftFactLocked(c, d, d.At)
		trimDrafts(c)
	} else {
		for i := range c.Drafts {
			if c.Drafts[i].Version == d.Version {
				if sameDraft(c.Drafts[i], d) {
					// A retry/resume of the same draft version keeps its
					// original archive fact (and sequence) untouched.
					c.Confirmable = d.Version
					return
				}
				c.Drafts[i] = d
				break
			}
		}
		e.enqueueDraftFactLocked(c, d, d.At)
	}
	c.Confirmable = d.Version
}

func sameDraft(a, b draft) bool {
	return a.Version == b.Version && a.RequestID == b.RequestID &&
		a.Title == b.Title && a.Body == b.Body && a.At.Equal(b.At) &&
		issueDupKey(a.Duplicates) == issueDupKey(b.Duplicates)
}

// Enter and return with e.mu held. The per-round lock closes the create
// capability against a late callback, without waiting on any other topic.
func (e *Engine) roundLocked(ctx context.Context, c *conversation, q dialog.Request, triggerSeq int64) (_ Turn, turnErr error) {
	cfg := e.cfg
	if cfg.Registry == nil || cfg.Token == "" {
		return Turn{}, unavailable
	}
	q.Project, q.NextVersion, q.Feishu = c.Project, c.NextVersion, c.Kind == "feishu"
	// Native session reuse (#998): the Connector participates in the
	// additive transport capability for every discussion round — ordinary
	// messages and the Start click alike (both enter through roundLocked).
	// Intake keeps failing closed for callers without the capability, so
	// declaring it changes nothing against an old Intake.
	q.Capabilities = append(q.Capabilities, dialog.CapabilityNativeSession)
	// The multi-item scope capability (#957): every round declares it, and
	// the conversation's durable exact scope travels back to Intake as
	// context. Intake's typed disposition (Response.Scope) decides keep vs
	// replace vs pause vs invalidate; the Connector stores exactly the
	// scope named there and never re-derives it from text.
	q.Capabilities = append(q.Capabilities, dialog.CapabilityProposalScope)
	if c.ActiveScope != nil {
		ctxScope := c.ActiveScope.Scope
		q.ProposalScope = &ctxScope
	}
	// The request carries the conversation's own persisted, authorized
	// association scope (#952); Intake does its own authenticated reads and
	// distinguishes missing, unreachable and no-association cases, so the
	// engine never duplicates desk reads under the lock. Nothing from topic
	// membership alone is injected: a participant's round carries only their
	// own associations.
	q.Issues = c.issueIDs()
	// Shared group-topic session boundary (#999): every member's round in a
	// bound Feishu group topic rides the topic's one shared native session,
	// bootstrapped only from the disclosable shared transcript below. P2p
	// and Web rounds keep their own per-conversation session scope.
	if key := feishuSessionKeyLocked(c); key != "" {
		q.SessionKey = key
		q.SharedMemory = e.feishuSharedMemoryLocked(c.Bot, c.Project, c.Chat, c.Root)
		// Structured disclosed-binding facts (#999 review fix): the issue IDs
		// the Connector itself confirmed delivered to this topic via bound
		// cards. Chat text is never scanned for bindings.
		q.SharedIssues = e.feishuSharedIssueIDsLocked(c.Bot, c.Project, c.Chat, c.Root)
		// A prior round's model output was not provably disclosed to the
		// topic: this round asks Intake to rebuild the shared session
		// generation from the ledger-only transcript (#999). The flag is
		// topic-scoped — any member's next round consumes it — and is
		// re-persisted for this round before the Intake call below and only
		// dropped after the round's reply is confirmed delivered: a timeout,
		// a lost response or a restart keeps it durable, and the idempotent
		// rebuild then simply runs again.
		if e.pendingSharedRebuildLocked(key) {
			q.SharedRebuild = true
		}
	}
	// 已结算交付版本快照（#958）：在授权范围确定之后注入。普通轮按本轮
	// 关联工单；共享话题轮先与本话题已确认披露的 SharedIssues 取交集——
	// 未披露的关联工单的快照事实绝不进共享会话。快照 payload 只含命中
	// 工单的证据条目与最小组绑定，不含其他成员的标题/诊断；Intake 到达
	// 后还会按自身授权重过滤。持有 e.mu，直接走锁内读取。
	snapshotScope := q.Issues
	shared := q.SessionKey != ""
	if shared {
		snapshotScope = snapshotScopeIntersect(q.Issues, q.SharedIssues)
	}
	q.DeliverySnapshots = e.deliverySnapshotsLocked(c, snapshotScope, shared)
	if e.archiveEnabledFor(c) {
		e.ensureArchiveBindingLocked(c)
		scope := c.archiveScope()
		q.IntakeScope = &scope
		q.ArchiveToken = c.ArchiveToken
		if q.ArchiveSeq == 0 && len(c.Messages) > 0 {
			q.ArchiveSeq = c.Messages[len(c.Messages)-1].Seq
		}
	}
	if q.Pending != nil {
		snapshot := *q.Pending
		q.Pending = &snapshot
	}
	// 用户事件在 base 之后到达的，本轮派生结果一律过期：不发布、不建单。
	// 每条已接受消息都有递增 Seq，所以即便中途裁剪把长度压回 base，
	// 尾部 Seq 的变化仍然暴露新事件——裁剪不能掩护过时写入。以触发本轮
	// 的消息/事件 Seq 为基线（普通消息和排队消息都是它自己的 Seq），
	// 而不是等待结束后重新读取的尾部。
	lastSeq := func() int64 {
		if n := len(c.Messages); n > 0 {
			return c.Messages[n-1].Seq
		}
		return 0
	}
	base := triggerSeq
	if base == 0 {
		base = lastSeq()
	}
	newerAccepted := func() bool { return lastSeq() != base }
	done := make(chan struct{})
	c.roundDone = done
	defer func() { close(done); c.roundDone = nil }()
	files := materialIndex(c.Messages)
	// The round's live action stream opens now and always closes on return:
	// done when a final reply reaches the user, failed on every error path,
	// so no channel stays stuck in a running state.
	e.beginRoundLocked(c)
	defer func() {
		if turnErr != nil {
			e.endRoundLocked(c, RoundFailed, turnErr.Error())
		} else {
			e.endRoundLocked(c, RoundDone, "")
		}
	}()
	var gate sync.Mutex
	var closed, attempted bool
	var issue protocol.Issue
	var createErr error
	create := func(ctx context.Context, title, body, key string) (protocol.Issue, error) {
		gate.Lock()
		defer gate.Unlock()
		if closed || attempted {
			return protocol.Issue{}, unavailable
		}
		attempted = true
		// Freshness (no newer accepted event) and the durable Pending intent
		// are committed in one e.mu critical section inside createGuarded.
		issue, createErr = e.createGuarded(ctx, c, q, title, body, key, func() bool { return !newerAccepted() })
		return issue, createErr
	}
	read := func(id string) ([]byte, error) { return e.readFile(files[id]) }
	// The optional desk capability (#955) binds this round's callback scope
	// to this conversation's scoped digest closure, generated and durably
	// saved before dispatch, and only when the round carries actual durable
	// authorization provenance (confirmation, authorized resume, or desk
	// series recovery). Ordinary rounds register without it.
	scope, release := e.registerDesk(c, create, read, q.ArchiveToken, q.IntakeScope, q.Confirm)
	if scope == "" {
		return Turn{}, unavailable
	}
	q.Scope = scope
	topicKey := q.SessionKey
	e.mu.Unlock()
	if topicKey != "" {
		// Persist the pending-disclosure fact BEFORE the Intake call that
		// can advance the shared native session (#999): from the moment
		// Intake runs, the session generation carries this round's model
		// output, which is not provably disclosed to the topic until the
		// reply's confirmed delivery. A restart anywhere between Intake
		// success and Feishu confirmation must keep the flag durable so the
		// next member's round rebuilds instead of resuming undisclosed
		// content. Clearing happens only on a fully confirmed raw
		// model-output reply (feishu process path, quiescent topic).
		// Crucially, a persist failure must not let the round advance the
		// shared session at all: the durable fact is the only thing a
		// restarted engine obeys, so the round fails here instead — the
		// trigger message is already journalled (its own save committed
		// before this point) and the bounded notice keeps the user's input
		// intact for a retry.
		if err := e.markSharedTopicRebuild(c.ID, "共享话题本轮模型输出尚未确认公开送达"); err != nil {
			// This round's one-turn desk callback capability was already
			// registered above; the shared call never runs, so the capability
			// must be revoked now instead of surviving the failed round (#999).
			release()
			e.mu.Lock() // roundLocked returns with the engine lock held
			return Turn{}, failStatus(503, "store", "共享话题状态未能落盘，本条消息已保留，请稍后重试")
		}
	}
	start := time.Now()
	// Real action events from the negotiated NDJSON stream feed this round's
	// live action stream in arrival order; an Intake answering plain JSON
	// simply emits nothing.
	onAction := func(ev dialog.Event) { e.roundEvent(c, ev.Phase, ev.Summary) }
	result, err := cfg.discussStream(ctx, q, onAction)
	release()
	gate.Lock()
	closed = true
	gate.Unlock()
	// The one-turn callback capability itself must never appear in either log.
	obs.External(ctx, "intake.discuss", q.Project, start, err, "session", protocol.RunSession(scope))
	// A 200 response can still be unusable. Conversely a lost response
	// after a successful create is a failed call even when the user gets an Issue.
	defer func() { cfg.health.discussion(err == nil && turnErr != unavailable) }()
	var item protocol.Item
	if issue.ID != "" {
		// Fetched while the engine lock is released, whether or not the round
		// then fails: a create whose binding persist failed is still a known
		// created issue, and the caller must be able to report it as such
		// instead of claiming nothing was created (#954).
		item = e.statusItem(ctx, q.Project, issue)
	}
	e.mu.Lock()
	if issue.ID == "" && newerAccepted() {
		// 派生读回晚于新事件：整轮作废——不发布草稿、不沿用、不追问，
		// 由最新消息的轮次继续。已建成的工单不受影响。
		return Turn{}, failStatus(409, "talk", "本轮结果已过期，已按最新的补充继续处理")
	}
	if createErr != nil {
		if issue.ID != "" {
			// The issue exists (e.g. the binding persist failed after a
			// successful create): carry the known item so the caller reports
			// the created issue, not a failed create from scratch (#954).
			return Turn{ConversationID: c.ID, Item: &item, Reply: item.Created()}, createErr
		}
		return Turn{}, createErr
	}
	turn := Turn{ConversationID: c.ID}
	if issue.ID == "" {
		// The lightweight convergence marker travels on every round that
		// did not create an issue; talkLocked turns it into a round token.
		turn.ReadyToDevelop = result.Ready
	}
	if issue.ID != "" {
		turn.Item, turn.Reply = &item, item.Created()
		if err != nil {
			return turn, nil
		}
	} else if err != nil {
		return Turn{}, unavailable
	}
	if result.Conflict == "mixed" {
		return Turn{}, failStatus(409, "Intake", "同一轮不能同时提交草稿和工单操作")
	}
	if result.Conflict == "changed" {
		// Only a genuine scoped recovery shape is accepted: the attempted
		// scope travels only as the Version-0 context copy, the user-facing
		// cause is present, and the disposition is a nil or byte-exact,
		// unauthorized kept echo. Anything else (an authorized payload, a
		// materialized scope, a missing cause, a kept echo with no stored
		// scope to preserve) is an inconsistent recovery and is rejected
		// without installing or rebinding any scope; the legacy unscoped
		// conflict keeps its plain 409.
		legacy := failStatus(409, "confirm", "复核期间工单列表再次变化，请稍后重试")
		if result.Question == "" || result.ProposalScope == nil || result.ProposalScope.Version != 0 {
			return Turn{}, legacy
		}
		if out := result.Scope; out != nil {
			if out.Authorized || out.Disposition != dialog.ScopeKept || (out.Scope != nil && c.ActiveScope == nil) {
				return Turn{}, legacy
			}
		}
		if err := applyScopeOutcomeLocked(c, &turn, result.Scope); err != nil {
			return Turn{}, err
		}
		turn.Question, turn.Reply = result.Question, result.Question
		return turn, nil
	}
	// The typed scope disposition (#957): the stored exact scope is the
	// single fact cards, authorization and execution use; the round's
	// payload is accepted only when it matches what is stored.
	if err := applyScopeOutcomeLocked(c, &turn, result.Scope); err != nil {
		return Turn{}, err
	}
	// An explicitly authorized round (clear natural-language start, no
	// second confirmation step) executes the durable scope directly.
	if result.Scope != nil && result.Scope.Authorized && scopeExecutableLocked(c) {
		st, serr := e.startScope(ctx, c, c.User)
		if serr != nil {
			return Turn{}, serr
		}
		turn.Reply = st.Reply
		turn.Item = st.Item
		// The authorized round is itself a scoped start turn: its group
		// identity travels exactly as on the explicit「开始开发」entry,
		// so an adapter binds its card patch to this group's receipt —
		// including the partial and interrupted ones.
		turn.StartGroupID = st.StartGroupID
		// The authorization is consumed at the shared completion transition in
		// finalizeScopeGroupLocked (before Done's first persistence) exactly as
		// the explicit「开始开发」entry does; a partial or interrupted one keeps
		// the token so the retry click resumes the running group (#957). The
		// turn never exposes a consumed token.
		if c.DevRound == "" {
			turn.DevRound = ""
		}
		return turn, nil
	}
	if result.Reuse != "" && q.Pending != nil && !q.Confirm && issue.ID == "" {
		c.Confirmable = q.Pending.Version
		reused, err := e.reuseLocked(ctx, c.User, c.ID, c.Confirmable, result.Reuse)
		if err != nil {
			return Turn{}, err
		}
		turn.Item = &reused
		turn.Reply = "已沿用 Issue " + issueRef(confirmRecord{IssueID: reused.Issue.ID, URL: reused.Issue.URL}) + "。"
		if line := reused.Reply(); line != "" {
			turn.Reply += "\n" + line
		}
	} else if d := result.Draft; d != nil && issue.ID == "" {
		if validateIssueDraft(d.Title, d.Body) != nil || d.RequestID == "" || !(d.Version == q.NextVersion || q.Pending != nil && d.Version == q.Pending.Version && d.RequestID == q.Pending.RequestID) {
			return Turn{}, unavailable
		}
		e.putDraftLocked(c, *d)
		if err := e.saveLocked(); err != nil {
			return Turn{}, err
		}
		if q.Confirm {
			if result.Conflict == "duplicates" {
				var ids []string
				for _, dup := range d.Duplicates {
					ids = append(ids, "#"+dup.ID)
				}
				return Turn{}, failStatus(409, "confirm", "存在相似 Issue %s，请先核对后明确选择再建单", strings.Join(ids, "、"))
			}
			return Turn{}, unavailable
		}
		turn.Draft = &DraftView{Version: d.Version, Title: d.Title, Body: d.Body, Duplicates: d.Duplicates}
		turn.Reply = dialog.DraftReplyText(turn.Draft)
	} else if result.Note != nil && issue.ID == "" {
		// 受控自然语言转交（#999）：结果处理区里的唯一一次受控评论写入。
		// 上方的新事件过期检查已把晚于新用户事件的派生结果整轮作废，
		// 这里只处理仍然新鲜的转交请求；回执不明先对账，不盲目重发。
		reply, noteErr := e.relayNote(ctx, c, relayTriggerID(q), result.Note)
		if noteErr != nil {
			return Turn{}, noteErr
		}
		turn.Reply = reply
		turn.NoteRelay = true
	} else if issue.ID == "" {
		if q.Confirm || result.Question == "" && len(result.Files) == 0 {
			return Turn{}, unavailable
		}
		turn.Question, turn.Reply = result.Question, result.Question
		// Only Intake's explicit provenance marker proves this text is the
		// round's complete raw model output (#999). A nonempty Question
		// alone is not proof: replacement/guard/scope/relay notices and an
		// older Intake that omits the marker leave the shared-topic flag
		// pending so the next round conservatively rebuilds from the
		// confirmed-public ledger. Result-hint branches above never set it.
		turn.ModelReply = result.ModelReply && result.Question != ""
	}
	if len(result.Files) != len(result.Content) || len(result.Files) > maxAttachments {
		return Turn{}, unavailable
	}
	remaining := webMaterialBytes
	if q.Feishu {
		remaining = fsMaterialBytes
	}
	for i, a := range result.Files {
		if a.ID != "" {
			original, ok := files[a.ID]
			if !ok {
				return Turn{}, unavailable
			}
			original.Description = a.Description
			a = original
		} else {
			if !validAttachmentName(a.Name) || a.Size <= 0 || a.Size != len(result.Content[i]) {
				return Turn{}, unavailable
			}
			a.Data = result.Content[i]
		}
		remaining -= a.Size
		if remaining < 0 {
			return Turn{}, unavailable
		}
		turn.Attachments = append(turn.Attachments, a)
	}
	if err := e.registerMaterialsLocked(c.ID, turn.Attachments); err != nil {
		return Turn{}, err
	}
	if err := e.writeMaterialFiles(turn.Attachments); err != nil {
		return Turn{}, err
	}
	for _, a := range turn.Attachments {
		e.enqueueAttachmentFactLocked(c, a, e.st.now())
	}
	return turn, nil
}

func (cfg Config) discuss(ctx context.Context, q dialog.Request) (dialog.Response, error) {
	return cfg.discussStream(ctx, q, nil)
}

// discussStream posts the round with explicit streaming negotiation. Action
// events arrive as NDJSON frames and are forwarded to onAction as they come
// (nil skips them); an Intake that answers plain JSON — including an old
// one that ignores the Accept header — is decoded exactly as before. The
// stream's terminal result or error frame decides the outcome; a stream cut
// before the terminal frame is a failed call, so no channel can stay stuck
// in an in-progress state on transport data alone.
func (cfg Config) discussStream(ctx context.Context, q dialog.Request, onAction func(dialog.Event)) (dialog.Response, error) {
	if cfg.streamFn != nil {
		// Test hook standing in for the HTTP round; production code never
		// sets it. Its raw (phase, summary) events surface as dialog events.
		return cfg.streamFn(ctx, q, func(phase, summary string) {
			if onAction != nil {
				onAction(dialog.Event{Phase: phase, Summary: summary})
			}
		})
	}
	if cfg.discussFn != nil {
		return cfg.discussFn(ctx, q)
	}
	var result dialog.Response
	b, err := json.Marshal(q)
	if err != nil {
		return result, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(cfg.Intake.URL, "/")+"/v1/discuss", bytes.NewReader(b))
	if err != nil {
		return result, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/x-ndjson, application/json")
	client := http.Client{Timeout: cfg.timeout(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return result, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return result, unavailable
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 80<<20))
	dec.DisallowUnknownFields()
	if !strings.Contains(res.Header.Get("Content-Type"), "ndjson") {
		if dec.Decode(&result) != nil || dec.Decode(new(any)) != io.EOF {
			return dialog.Response{}, unavailable
		}
		return result, nil
	}
	for {
		var f dialog.Frame
		if err := dec.Decode(&f); err != nil {
			return dialog.Response{}, unavailable
		}
		set := 0
		if f.Event != nil {
			set++
		}
		if f.Result != nil {
			set++
		}
		if f.Error != "" {
			set++
		}
		if set != 1 {
			return dialog.Response{}, unavailable
		}
		switch {
		case f.Event != nil:
			if onAction != nil {
				onAction(*f.Event)
			}
		case f.Result != nil:
			return *f.Result, nil
		default:
			return dialog.Response{}, unavailable
		}
	}
}
