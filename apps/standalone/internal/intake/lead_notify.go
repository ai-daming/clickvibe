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

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	body := c.Text
	if c.Role == "lead" {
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
	if c.Role != "server" {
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
