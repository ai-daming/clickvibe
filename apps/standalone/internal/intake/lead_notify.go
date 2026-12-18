package intake

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/protocol"
)

// Only the original Feishu topic gets push replies. Reading an existing
// Issue from a different topic never subscribes the group to notifications.
func (h *feishuHub) notifyIssue(it protocol.Item, c protocol.Comment) {
	project, issue := it.Project, it.Issue.ID
	if project != h.cfg.Project {
		return
	}
	h.delivery.Lock()
	defer h.delivery.Unlock()
	var root string
	h.eng.mu.Lock()
	// A deferred approval result edits an existing message. Only its
	// receiving hub has the original click in the persisted dedup records.
	update := c.Role == "server" && c.ID != ""
	if update {
		if _, ok := h.eng.st.st.Events[fsDedupMid+c.ID]; !ok {
			h.eng.mu.Unlock()
			return
		}
	}
	for _, conv := range h.eng.st.st.Convs {
		if conv.Kind != "feishu" || conv.Project != project || conv.IssueID != issue || conv.Reused || conv.Root == "" {
			continue
		}
		if h.cfg.socketChat != "" && h.cfg.socketChat != conv.Chat {
			continue
		}
		uid := conv.User[strings.LastIndexByte(conv.User, ':')+1:]
		if h.allowedUser(uid) {
			root = conv.Root
			break
		}
	}
	h.eng.mu.Unlock()
	if root == "" {
		return
	}
	if update {
		b := cardBind{Root: root, Issue: issue, Head: it.PR.Head, Action: "approve"}
		result := h.approvalResult(b, it, nil, nil)
		if it.PR.Head == "" {
			// The server withdrew the candidate for another pass by Lead.
			result = cardResult{title: "#" + issue + " 已退回开发", body: protocol.Diagnostic(it.Detail), color: "orange"}
		}
		h.updateCard(b, c.ID, "finish-"+c.ID, result)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	body := c.Text
	if c.Role == "lead" && it.QuestionID != "" && it.QuestionID == c.RequestID {
		body = "🟠 等待你答复 · #" + issue + " · Lead\n" + body + "\n\n请在本话题直接回复，原 Team 会继续。"
	} else if c.Role == "lead" {
		body = "Lead · #" + issue + "\n" + body
	}
	text := []rune(body)
	for n := 0; n < len(text); n += fsMaxReply {
		key := fmt.Sprintf("%s/%s/%s/%d", c.Role, root, c.RequestID, n)
		if err := h.cli.reply(ctx, root, key, string(text[n:min(n+fsMaxReply, len(text))])); err != nil {
			log.Printf("intake: 飞书话题通知未确认: %s", errMessage(err, h.secrets))
			return
		}
	}
	if c.Role == "server" {
		h.actions(ctx, root, c.RequestID, it)
	}
}
func (h *feishuHub) actions(ctx context.Context, root, key string, it protocol.Item) {
	if err := h.sendActions(ctx, root, key, it); err != nil {
		log.Printf("飞书工单操作卡片未确认送达 %s", errMessage(err, h.secrets))
	}
}

// Lifecycle notices stay in the original Web conversation. Lead replies
// already come from the Issue itself.
func (e *Engine) notifyWeb(it protocol.Item, c protocol.Comment) {
	if c.Role != "server" || c.ID != "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, conv := range e.st.st.Convs {
		if conv.Kind != "web" || conv.Reused || conv.Project != it.Project || conv.IssueID != it.Issue.ID {
			continue
		}
		conv.Messages = append(conv.Messages, message{Role: "server", Text: c.Text, At: c.At})
		trimMessages(conv)
		if err := e.st.save(); err != nil {
			log.Printf("Web 工单通知保存失败 %s", errMessage(err, e.secrets))
		}
		return
	}
}

// The same binding that holds Web uploads receives notices. Only the
// original user sees these private receipts in the Issue thread.
func (e *Engine) createdWeb(ctx context.Context, c *conversation, i protocol.Issue) {
	if c.Kind != "web" {
		return
	}
	it := e.statusItem(ctx, c.Project, i)
	c.Messages = append(c.Messages, message{Role: "server", Text: it.Created(), At: e.st.now()})
	trimMessages(c)
}
