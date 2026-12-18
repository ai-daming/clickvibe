package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// Match an authenticated web user to the same issue across reloads, including
// issues created outside the Web Console. Never join another user's chat.
func (e *Engine) webChat(user, project, id string) *conversation {
	var latest *conversation
	for _, c := range e.st.st.Convs {
		if c.User == user && c.Project == project && c.IssueID == id && c.Kind != "feishu" && (latest == nil || c.UpdatedAt.After(latest.UpdatedAt)) {
			latest = c
		}
	}
	return latest
}

func (h *Handler) discussion(w http.ResponseWriter, r *http.Request, user string) {
	q := r.URL.Query()
	project, id := q.Get("project"), q.Get("issue")
	if project == "" || id == "" {
		writeErr(w, failStatus(400, "discussion", "缺少项目或工单"))
		return
	}
	e := h.eng
	e.mu.Lock()
	var local []message
	var convID string
	if c := e.webChat(user, project, id); c != nil {
		// Copy inside the lock: attachment slices stay valid after unlock.
		local = append([]message(nil), c.Messages...)
		convID = c.ID
	}
	e.mu.Unlock()
	item, comments, err := e.desk.Discussion(r.Context(), project, id)
	if err != nil {
		writeErr(w, causef("desk", e.secrets, err))
		return
	}
	// Local attachment bytes are merged back onto their own round only;
	// drafts, pre-binding private chat and other users' attachments are
	// never exposed here.
	v := &ConvView{Item: &item, ID: convID, Project: project, IssueID: id, Messages: commentMessages(comments, local)}
	writeJSON(w, 200, v)
}

// webDevelopment opens (or finds) the caller's conversation for one issue
// page and delivers the message as an issue comment. The desk's single-issue
// query locates the ticket — closed ones included — without scanning the
// project. A bound conversation never runs a model round.
func (e *Engine) webDevelopment(ctx context.Context, in TalkInput) (Turn, error) {
	if in.ConversationID != "" {
		return Turn{}, failStatus(400, "discussion", "开发对话按项目和工单定位")
	}
	e.mu.Lock()
	if c := e.webChat(in.User, in.Project, in.Issue); c != nil {
		return e.boundTurnLocked(ctx, c, in.Text, in.Attachments, nil)
	}
	e.mu.Unlock()
	item, err := e.desk.Item(ctx, in.Project, in.Issue)
	if err != nil {
		if errors.Is(err, protocol.ErrIssueNotFound) {
			return Turn{}, failStatus(404, "discussion", "找不到这张工单")
		}
		return Turn{}, causef("desk", e.secrets, err)
	}
	e.mu.Lock()
	c := e.webChat(in.User, in.Project, in.Issue)
	if c == nil {
		c = e.st.newConversation("development", in.User, in.Project, "")
		c.IssueID, c.IssueURL = item.Issue.ID, item.Issue.URL
		e.st.evict()
	}
	return e.boundTurnLocked(ctx, c, in.Text, in.Attachments, &item)
}

// chatActions carries the one draft the user can still confirm this round.
// Scope is fixed by the authenticated channel: no tool accepts a project,
// sender or draft version from the model, and no chat message can operate an
// already created issue — bound conversations never reach the model at all.
type chatActions struct {
	mu      sync.Mutex
	pending *draft
	// request holds the round's single proposal: confirm on the pending
	// draft, or reuse one candidate from its duplicates.
	request protocol.Action
	// finished flips once the model run has ended; later tool calls are
	// refused inside the lock instead of mutating the finished round.
	finished bool
}

func newChatActions(c *conversation, pending int) *chatActions {
	a := &chatActions{}
	if pending != 0 && c.IssueID == "" {
		for i := range c.Drafts {
			if c.Drafts[i].Version == pending {
				a.pending = &c.Drafts[i]
				break
			}
		}
	}
	return a
}

func (a *chatActions) context() string {
	if a.pending != nil {
		return fmt.Sprintf("\n\n可选草稿（背景资料）\n%s\n只有本轮明确同意这份草稿时，才用 cv_use_draft。明确要求沿用时提供 reuse 工单号，另建时留空。有修改则重新讨论。", draftReplyText(&DraftView{Title: a.pending.Title, Body: a.pending.Body, Version: a.pending.Version, Duplicates: a.pending.Duplicates}))
	}
	return ""
}

var useDraftTool = modeltools.Definition{Name: "cv_use_draft", Description: "依照当前草稿建单，或提供 reuse 沿用草稿列出的相似 Issue。", Schema: json.RawMessage(`{"type":"object","properties":{"reuse":{"type":"string"}},"additionalProperties":false}`)}

func (a *chatActions) tools(h modeltools.Handler) modeltools.Handler {
	if a.pending != nil {
		h.Definitions = append(h.Definitions, useDraftTool)
	}
	next := h.Call
	h.Call = func(id, name string, args json.RawMessage) modeltools.Result {
		if name != "cv_use_draft" {
			return next(id, name, args)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		var q struct{ Reuse string }
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.DisallowUnknownFields()
		if a.finished {
			return modeltools.Reply("", errors.New("本轮已结束，不能提交新请求"))
		}
		if a.pending == nil || dec.Decode(&q) != nil {
			return modeltools.Reply("", errors.New("没有可用的草稿"))
		}
		op := protocol.Action{Action: "confirm"}
		if reuse := strings.TrimSpace(q.Reuse); reuse != "" {
			op.Action, op.Issue = "reuse", reuse
		}
		if a.request.Action != "" && a.request != op {
			return modeltools.Reply("", errors.New("本轮已有其他请求"))
		}
		a.request = op
		return modeltools.Reply("已提交请求，等待系统核实用户意愿和操作结果。", nil)
	}
	return h
}

// apply executes the round's single confirm or reuse request against the
// conversation's own pending draft. The server-side safety checks stay in
// confirmLocked and reuseLocked: ownership, version freshness, candidate
// membership and the duplicate acknowledgement.
func (a *chatActions) apply(ctx context.Context, e *Engine, c *conversation) (*protocol.Item, string, error) {
	op := a.request
	d := a.pending
	c.Confirmable = d.Version
	if op.Action == "reuse" {
		item, err := e.reuseLocked(ctx, c.User, c.ID, d.Version, op.Issue)
		if err != nil {
			return nil, "", err
		}
		reply := "已沿用 Issue " + issueRef(confirmRecord{IssueID: item.Issue.ID, URL: item.Issue.URL}) + "。"
		if line := item.Reply(); line != "" {
			reply += "\n" + line
		}
		return &item, reply, nil
	}
	var ack []string
	for _, dup := range d.Duplicates {
		ack = append(ack, dup.ID)
	}
	issue, err := e.confirmLocked(ctx, c.User, c.ID, d.Version, ack)
	if err != nil {
		return nil, "", err
	}
	// One status read after the confirmed create; a failed read still
	// reports the created issue with an unconfirmed status.
	item := e.statusItem(ctx, c.Project, issue)
	return &item, item.Created(), nil
}
