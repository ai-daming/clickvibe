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
func (h *feishuHub) notifyLead(project, issue string, c protocol.Comment) {
	if project != h.cfg.Project {
		return
	}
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
	text := []rune("Lead · #" + issue + "\n" + c.Text)
	for n := 0; n < len(text); n += fsMaxReply {
		key := fmt.Sprintf("lead/%s/%s/%d", root, c.RequestID, n)
		if err := h.cli.reply(ctx, root, key, string(text[n:min(n+fsMaxReply, len(text))])); err != nil {
			log.Printf("intake: Lead 评论已写入工单，飞书话题通知未确认: %s", errMessage(err, h.secrets))
			return
		}
	}
}
