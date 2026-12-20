package connector

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"sync"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issues created outside Feishu (GitHub, Web Console) have no original
// Feishu topic. When such an issue produces its first lifecycle notice in a
// project bound to a Feishu group, the hub opens exactly one top-level group
// message as the issue's topic root and persists the binding, so every later
// notice, card and reply is collected under that single topic. Feishu's uuid
// dedup key stays stable per issue, so a retry of the same logical send can
// never open a second topic even across concurrent notifications.

// fsBroadcastUser marks the auto-created announcement conversation: it has
// no original Feishu proposer, so every allowedUser member of the bound
// group may reply there and act on its cards, subject to the approver list
// for approvals.
const fsBroadcastUser = "feishu:broadcast"

// rootMu serializes topic-root creation across the notify and progress
// callbacks, which the Server may invoke concurrently for one issue.
var rootMu sync.Mutex

// topicRootText renders the top-level announcement: issue number, title,
// link and the start notice, all from safe business facts only.
func topicRootText(it protocol.Item) string {
	head := "#" + it.Issue.ID
	if s := statusText(it.Status); s != "" {
		head += " · " + s
	} else {
		head += " · 开工"
	}
	lines := []string{"🚀 " + head}
	if t := strings.TrimSpace(it.Issue.Title); t != "" {
		lines = append(lines, "标题："+clipRunes(t, 150))
	}
	if u := cardPRLink(it.Issue.URL); u != "" {
		lines = append(lines, "链接："+u)
	}
	lines = append(lines, "工单进展与审批将在此话题内播报，群内成员可直接回复与 Lead 沟通。")
	return strings.Join(lines, "\n")
}

// broadcastConvLocked returns the auto-created announcement conversation
// bound to the issue, or nil. The caller holds h.eng.mu.
func (h *feishuHub) broadcastConvLocked(project, issue string) *conversation {
	for _, c := range h.eng.st.st.Convs {
		if c.Kind == "feishu" && !c.Reused && c.User == fsBroadcastUser &&
			c.Chat == h.cfg.socketChat && c.Project == project && c.IssueID == issue {
			return c
		}
	}
	return nil
}

// ensureTopicRoot returns the topic root for the issue, opening the group
// announcement when neither an original Feishu topic nor a persisted root
// exists yet. It persists the binding before any caller keeps using it; a
// send that was not confirmed never writes a binding, so a later notice can
// retry once the condition recovers. Returns "" when no root is reachable.
func (h *feishuHub) ensureTopicRoot(project, issue string, it protocol.Item) string {
	if h.cfg.socketChat == "" {
		return ""
	}
	rootMu.Lock()
	defer rootMu.Unlock()
	h.eng.mu.Lock()
	c := h.broadcastConvLocked(project, issue)
	if c == nil {
		// An issue with an original Feishu topic binding never gets a second,
		// auto-created topic, even when its original proposer is no longer
		// allowed and the original topic is currently unreachable.
		for _, o := range h.eng.st.st.Convs {
			if o.Kind == "feishu" && !o.Reused && o.User != fsBroadcastUser && o.Root != "" &&
				o.Project == project && o.IssueID == issue {
				h.eng.mu.Unlock()
				return ""
			}
		}
		c = h.eng.st.newConversation("feishu", fsBroadcastUser, project, h.cfg.socketChat)
		c.IssueID, c.IssueURL = issue, it.Issue.URL
		c.UpdatedAt = h.eng.st.now()
		if err := h.eng.st.save(); err != nil {
			h.eng.st.dropConv(c.ID)
			h.eng.mu.Unlock()
			log.Printf("intake: feishu 话题根绑定未持久化，恢复后重试: %s", errMessage(err, h.secrets))
			return ""
		}
	}
	h.eng.mu.Unlock()
	if root := c.Root; validFsID(root) {
		return root
	}

	// One bounded network step outside every lock. A retry of this logical
	// send reuses the same uuid, so Feishu dedups it to the same message.
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	content, _ := json.Marshal(map[string]string{"text": topicRootText(it)})
	id, err := h.cli.postTop(ctx, h.cfg.socketChat, "topic-"+project+"/"+issue, "text", string(content))
	if err == nil && !validFsID(id) {
		err = failf("feishu 话题根", "服务返回非法消息号")
	}
	if err != nil {
		log.Printf("intake: feishu 话题根未确认，不写入绑定: %s", errMessage(err, h.secrets))
		return ""
	}
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	if c := h.broadcastConvLocked(project, issue); c != nil {
		c.Root = id
		c.UpdatedAt = h.eng.st.now()
		if err := h.eng.st.save(); err != nil {
			// The message exists with this id; the in-memory root keeps this
			// process working. A restart before persistence retries the same
			// uuid, which Feishu dedups to the same message.
			log.Printf("intake: feishu 话题根消息号未持久化: %s", errMessage(err, h.secrets))
		}
	}
	return id
}
