package intake

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// makeAgentRequest is the legacy inline-only entry kept for the execute
// path; it shares one implementation with the service method.
func makeAgentRequest(opts WorkerOptions, r record, repo config.Repo) (intakeagent.Request, func(), error) {
	return buildAgentRequest(context.Background(), nil, store.IntakeRow{}, opts, r, repo)
}
