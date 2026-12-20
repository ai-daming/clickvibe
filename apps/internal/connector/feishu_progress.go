package connector

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// One progress status card per issue, maintained in the issue's original
// Feishu topic. The Server serializes ticks per issue and invokes the
// callback outside every lock, so onProgress simply renders one bounded
// synchronous update: it never holds eng.mu or the delivery lock across a
// network request and never retries on its own.

const (
	fsProgressThrottle   = 30 * time.Second // minimum spacing for same-stage pulse updates
	fsProgressSentinel   = "-"              // persisted before the first POST; a restart can never repost
	fsProgressStageRunes = 64               // stage is a short protocol label
	fsProgressPulseRunes = 600              // one bounded pulse line
)

// onProgress is the frozen OnProgress callback. Different issues may run
// concurrently; per-issue order is the Server's contract. Each call performs
// at most one bounded network step: POST the first card, or PATCH the single
// existing one.
func (h *feishuHub) onProgress(project, issue string, s protocol.ProgressSummary, started bool) {
	if project != h.cfg.Project || issue == "" {
		return
	}
	h.eng.mu.Lock()
	c := h.topicTargetLocked(project, issue)
	if c == nil && started {
		// A non-Feishu issue in a bound group gets its announcement topic on
		// the first (started) tick, then keeps its progress card there.
		h.eng.mu.Unlock()
		h.ensureTopicRoot(project, issue, protocol.Item{Project: project, Issue: protocol.Issue{ID: issue}})
		h.eng.mu.Lock()
		c = h.topicTargetLocked(project, issue)
	}
	if c == nil || c.Root == "" || (c.ProgressCardID == "" && !started) || c.ProgressCardID == fsProgressSentinel {
		// No reachable original topic, nothing may create the card yet, or
		// a first send already happened (badly or well): never POST again.
		h.eng.mu.Unlock()
		return
	}
	cardID, cid, root := c.ProgressCardID, c.ID, c.Root
	last, at, failed := c.progLast, c.progAt, c.progFailed
	now := h.eng.st.now()
	unchanged := s.Stage == last.Stage && s.NeedsAction == last.NeedsAction
	if s == last || (unchanged && (failed || now.Sub(at) < fsProgressThrottle)) {
		// Identical content, a failed stage without a key change, or a
		// same-stage pulse inside the throttle window: nothing to render.
		h.eng.mu.Unlock()
		return
	}
	if cardID == "" {
		// Persist the reserved sentinel before any network: from now on a
		// restart, an unknown outcome or a bad message id can never produce
		// a second card.
		c.ProgressCardID = fsProgressSentinel
		if err := h.eng.st.save(); err != nil {
			c.ProgressCardID = "" // nothing was sent; a later tick may try again
			h.eng.mu.Unlock()
			log.Printf("intake: feishu 进展卡片未持久化，首发取消: %s", errMessage(err, h.secrets))
			return
		}
	}
	h.eng.mu.Unlock()

	// The single bounded network step runs outside every lock.
	ctx, cancel := context.WithTimeout(context.Background(), fsNoticeTimeout)
	defer cancel()
	if cardID == "" {
		id, err := h.cli.sendCard(ctx, root, "progress-"+root, progressCard(issue, s))
		if err == nil && (!validFsID(id) || id == root) {
			err = failf("feishu 进展卡片首发", "服务返回非法消息号")
		}
		if err != nil {
			log.Printf("intake: feishu 进展卡片首发未确认: %s", errMessage(err, h.secrets))
			return
		}
		h.eng.mu.Lock()
		defer h.eng.mu.Unlock()
		if c := h.eng.st.st.Convs[cid]; c != nil {
			c.ProgressCardID = id
			c.progLast, c.progAt, c.progFailed = s, now, false
		}
		if err := h.eng.st.save(); err != nil {
			// The card exists with this id; in-memory updates keep patching
			// it until the process exits, and the persisted sentinel still
			// forbids a repost after a restart.
			log.Printf("intake: feishu 进展卡片消息号未持久化: %s", errMessage(err, h.secrets))
		}
		return
	}
	if err := h.cli.patchCard(ctx, cardID, progressCard(issue, s)); err != nil {
		log.Printf("intake: feishu 进展卡片更新未确认: %s", errMessage(err, h.secrets))
		h.markProgress(cid, s, now, true)
		return
	}
	h.markProgress(cid, s, now, false)
}

// markProgress records one attempt's outcome on the conversation. progLast
// drives the identical-summary skip and the throttle; progFailed suppresses
// same-stage retries until the stage or the action flag changes.
func (h *feishuHub) markProgress(convID string, s protocol.ProgressSummary, at time.Time, failed bool) {
	h.eng.mu.Lock()
	defer h.eng.mu.Unlock()
	if c := h.eng.st.st.Convs[convID]; c != nil {
		c.progLast, c.progAt, c.progFailed = s, at, failed
	}
}

// progressCard renders the status card from safe business facts only: the
// issue number, stage, pulse and the two fixed copy lines. No buttons, no
// links, no free-form platform detail.
func progressCard(issue string, s protocol.ProgressSummary) map[string]any {
	color, action := "blue", "当前无需你操作"
	if s.NeedsAction {
		color, action = "orange", "需要你拍板"
	}
	md := "阶段：" + clipRunes(strings.TrimSpace(s.Stage), fsProgressStageRunes)
	if pulse := strings.TrimSpace(s.Pulse); pulse != "" {
		md += "\n" + clipRunes(pulse, fsProgressPulseRunes)
	}
	md += "\n" + action
	return map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]any{"tag": "plain_text", "content": "#" + issue + " 开发进展"},
			"template": color,
		},
		"body": map[string]any{"elements": []any{
			map[string]any{"tag": "markdown", "content": md},
		}},
	}
}
