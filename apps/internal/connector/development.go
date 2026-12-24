package connector

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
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
	reqID := strings.TrimSpace(in.RequestID)
	if reqID != "" {
		// Never merge distinct identities: a separator-bearing or over-long
		// id is rejected so the client fixes it, not silently flattened
		// into a wrong claim.
		if len([]rune(reqID)) > maxRoundRefRunes || strings.ContainsFunc(reqID, func(r rune) bool { return r == '\n' || r == '\r' || r == '\t' || r == 0 }) {
			return Turn{}, failStatus(400, "input", "request_id 无效或超过 %d 字上限", maxRoundRefRunes)
		}
	}
	e.mu.Lock()
	if c := e.webChat(in.User, in.Project, in.Issue); c != nil {
		return e.boundTurnLocked(ctx, c, reqID, in.Text, in.Attachments, in.ExpectedWaitID, nil)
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
	return e.boundTurnLocked(ctx, c, reqID, in.Text, in.Attachments, in.ExpectedWaitID, &item)
}
