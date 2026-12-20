package connector

import (
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// One in-memory view is shared by the Web engine and every socket group.
// Only the outcome of a completed call or a socket event is retained.
type channelHealth struct {
	mu       sync.Mutex
	channels protocol.Channels
}

func newChannelHealth(cfg Config) *channelHealth {
	c := protocol.Channels{}
	c.Intake.State, c.Feishu.State = "disabled", "disabled"
	if cfg.Intake.URL != "" {
		c.Intake.State = "unknown"
	}
	if cfg.Feishu.enabled() {
		c.Feishu.State = "webhook"
	}
	return &channelHealth{channels: c}
}

func (h *Handler) ChannelStatus() protocol.Channels {
	health := h.cfg.health
	health.mu.Lock()
	defer health.mu.Unlock()
	return health.channels
}

func (h *channelHealth) socket(state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now().UTC()
	h.channels.Feishu = protocol.ChannelStatus{State: state, At: &now}
}

func (h *channelHealth) discussion(ok bool) {
	if h == nil {
		return
	}
	state := "ok"
	if !ok {
		state = "error"
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now().UTC()
	h.channels.Intake = protocol.ChannelStatus{State: state, At: &now}
}
