package runner

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Keep the public Issue and its verification binding together. A reply may change
// the title or checkboxes without changing the normalized evidence digest.
type workerIssueSnapshot struct {
	digest string
	text   string
}

func workerIssueText(item issue.Issue) string {
	if strings.TrimSpace(item.Title) == "" && strings.TrimSpace(item.Body) == "" {
		return ""
	}
	return fmt.Sprintf("Issue #%d: %s\n%s", item.Number, item.Title, item.Body)
}

func (c *TaskController) issueForSpawn() workerIssueSnapshot {
	if lead := c.actors[c.leadID]; lead != nil && lead.operation != nil {
		if next := lead.operation.issue; next != nil && *next != c.workerIssue {
			// Either version might be visible until the driver acknowledges delivery.
			return workerIssueSnapshot{}
		}
	}
	return c.workerIssue
}

func (c *TaskController) settleWorkerIssue(next *workerIssueSnapshot, err error) {
	if next == nil {
		return
	}
	switch {
	case err == nil:
		c.workerIssue = *next
	case errors.Is(err, ErrSteerUnsupported), errors.Is(err, ErrSessionIdle):
		// The previous version is still in use.
	default:
		c.workerIssue = workerIssueSnapshot{}
	}
}

func needsIntegrationBrief(messages []store.ActorMessage) bool {
	for _, message := range messages {
		switch message.Kind {
		case "worker_finished", "worker_failed", "worker_stalled", "human_reply":
			return true
		}
	}
	return false
}
