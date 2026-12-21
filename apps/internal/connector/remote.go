package connector

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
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
var disabled = failStatus(503, "Intake", "需求讨论未启用（讨论服务或模型未配置），暂时无法讨论；已有工单仍可查看和讨论")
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
func (e *Engine) talkLocked(ctx context.Context, c *conversation, text string, files []Attachment) (Turn, error) {
	defer e.mu.Unlock()
	if c.busy {
		return Turn{}, busy
	}
	if c.Pending != nil {
		// Only resume the already authorized, journalled operation. Never
		// make a private follow-up public during an uncertain handoff.
		c.busy = true
		defer func() { c.busy = false }()
		turn, err := e.resumeLocked(ctx, c)
		if err == nil {
			turn.Reply += " 本条消息没有发到工单，请在工单中继续。"
		}
		return turn, err
	}
	if e.cfg.Intake.URL == "" {
		return Turn{}, disabled
	}
	if err := e.registerMaterialsLocked(c.ID, files); err != nil {
		return Turn{}, err
	}
	if err := e.writeMaterialFiles(files); err != nil {
		return Turn{}, err
	}
	c.busy = true
	defer func() { c.busy = false }()
	q := dialog.Request{Pending: current(c)}
	c.Confirmable = 0
	// Any new user message invalidates a previous round's「开始开发」
	// button before the round runs.
	c.DevRound = ""
	c.UpdatedAt = e.st.now()
	// 追加消息是真正的重新激活，归档标记随之清除；仅查看不清。
	c.ArchivedAt = time.Time{}
	c.Messages = append(c.Messages, message{At: c.UpdatedAt, Role: "user", Text: text, Attachments: files})
	trimMessages(c)
	if err := e.st.save(); err != nil {
		return Turn{}, err
	}
	q.Messages = c.Messages[max(0, len(c.Messages)-21):]
	turn, err := e.roundLocked(ctx, c, q)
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
		// clears it again.
		c.DevRound = rand.Text()
		turn.DevRound = c.DevRound
	}
	c.UpdatedAt = e.st.now()
	c.Messages = append(c.Messages, message{Role: role, At: c.UpdatedAt, Text: turn.Reply, DraftVersion: version, Attachments: turn.Attachments})
	trimMessages(c)
	return turn, e.st.save()
}

func (e *Engine) Confirm(ctx context.Context, user, id string, version int, ack []string) (protocol.Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c := e.st.st.Convs[id]
	if c == nil || c.User != user {
		return protocol.Issue{}, failStatus(403, "confirm", "会话不存在或当前用户无权操作")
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
	if c.IssueID != "" || d == nil || d.Version != version {
		return protocol.Issue{}, failStatus(409, "confirm", "草稿版本不存在或已过期")
	}

	c.confirming = make(chan struct{})
	c.busy = true
	defer func() { close(c.confirming); c.confirming = nil; c.busy = false }()
	var turn Turn
	var err error
	if c.Pending != nil {
		turn, err = e.resumeLocked(ctx, c)
	} else if e.cfg.Intake.URL == "" {
		return protocol.Issue{}, disabled
	} else {
		turn, err = e.roundLocked(ctx, c, dialog.Request{Pending: d, Confirm: true, Ack: ack})
	}
	if err != nil {
		return protocol.Issue{}, err
	}
	if turn.Item == nil {
		return protocol.Issue{}, unavailable
	}
	c.Messages = append(c.Messages, message{Role: "server", At: e.st.now(), Text: turn.Reply})
	trimMessages(c)
	return turn.Item.Issue, e.st.save()
}

// Server.Create first checks the request receipt, then the host's marker
// before writing. A new model round could issue a new key for the same work.
func (e *Engine) resumeLocked(ctx context.Context, c *conversation) (Turn, error) {
	d := *c.Pending
	e.mu.Unlock()
	defer e.mu.Lock()
	issue, err := e.create(ctx, c, dialog.Request{Pending: &d, Confirm: true}, d.Title, d.Body, d.RequestID)
	if err != nil {
		return Turn{}, err
	}
	item := e.statusItem(ctx, c.Project, issue)
	return Turn{ConversationID: c.ID, Item: &item, Reply: item.Created()}, nil
}

// A create may finish even if either HTTP response is lost. Persist both the
// request identity before dispatch and the verified binding before replying.
func (e *Engine) create(ctx context.Context, c *conversation, q dialog.Request, title, body, key string) (protocol.Issue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if key == "" || validateIssueDraft(title, body) != nil || c.IssueID != "" {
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
	putDraft(c, d)
	c.Pending = &d
	if err := e.st.save(); err != nil {
		c.Pending = previous
		return protocol.Issue{}, failStatus(503, "建单", "请求记录保存失败，尚未提交")
	}
	e.mu.Unlock()
	issue, err := e.desk.Create(ctx, c.Project, title, body, key)
	e.mu.Lock()
	if err != nil || issue.ID == "" {
		return protocol.Issue{}, failStatus(503, "建单", "结果尚未确认，重试时将核对原请求 [已脱敏]")
	}
	c.IssueID, c.IssueURL, c.Pending = issue.ID, issue.URL, nil
	c.ArchivedAt = time.Time{} // 绑定是真正的重新激活，归档标记随之清除
	c.UpdatedAt = e.st.now()
	c.Confirms[d.Version] = confirmRecord{IssueID: issue.ID, URL: issue.URL, Title: issue.Title, Body: issue.Body, At: c.UpdatedAt}
	if err := e.st.save(); err != nil {
		return issue, failStatus(503, "建单", "工单已创建，绑定保存失败，请核对工单")
	}
	return issue, nil
}

func putDraft(c *conversation, d draft) {
	if d.Version == c.NextVersion {
		c.Drafts = append(c.Drafts, d)
		c.NextVersion++
		trimDrafts(c)
	} else {
		for i := range c.Drafts {
			if c.Drafts[i].Version == d.Version {
				c.Drafts[i] = d
				break
			}
		}
	}
	c.Confirmable = d.Version
}

// Enter and return with e.mu held. The per-round lock closes the create
// capability against a late callback, without waiting on any other topic.
func (e *Engine) roundLocked(ctx context.Context, c *conversation, q dialog.Request) (_ Turn, turnErr error) {
	cfg := e.cfg
	if cfg.Registry == nil || cfg.Token == "" {
		return Turn{}, unavailable
	}
	q.Project, q.NextVersion, q.Feishu = c.Project, c.NextVersion, c.Kind == "feishu"
	if q.Pending != nil {
		snapshot := *q.Pending
		q.Pending = &snapshot
	}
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
		issue, createErr = e.create(ctx, c, q, title, body, key)
		return issue, createErr
	}
	read := func(id string) ([]byte, error) { return e.readFile(files[id]) }
	scope, release := cfg.Registry.Register(c.Project, e.desk, create, read)
	q.Scope = scope
	e.mu.Unlock()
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
	if issue.ID != "" && createErr == nil {
		item = e.statusItem(ctx, q.Project, issue)
	}
	e.mu.Lock()
	if createErr != nil {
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
		return Turn{}, failStatus(409, "confirm", "复核期间工单列表再次变化，请稍后重试")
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
		putDraft(c, *d)
		if err := e.st.save(); err != nil {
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
	} else if issue.ID == "" {
		if q.Confirm || result.Question == "" && len(result.Files) == 0 {
			return Turn{}, unavailable
		}
		turn.Question, turn.Reply = result.Question, result.Question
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
	return turn, e.writeMaterialFiles(turn.Attachments)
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
