package runner

import (
	"log/slog"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// phaseTimingAttrs builds the bounded, structured attribute set for one
// timing milestone of a completed engine phase (#378). The payload carries
// only safe repo/task identity, exact commit IDs given by the caller,
// numeric durations and the advisory phase/outcome — never prompts, command
// bodies or raw causes.
func phaseTimingAttrs(task *store.Task, phase string, started time.Time, fields ...any) []any {
	now := time.Now()
	attrs := []any{"phase", phase, "task", task.ID, "repo", task.Repo,
		"issue", task.IssueNumber, "elapsed_ms", now.Sub(started).Milliseconds()}
	if task.PRNumber > 0 {
		attrs = append(attrs, "pr", task.PRNumber)
	}
	if !task.CreatedAt.IsZero() {
		attrs = append(attrs, "task_age_ms", now.Sub(task.CreatedAt).Milliseconds())
	}
	return append(attrs, fields...)
}

// logPhaseTiming emits one bounded, structured timing milestone for a
// completed engine phase (#378). Call sites are terminal phase boundaries
// only (candidate freeze, CI-wait green, merge readbacks), so the volume
// stays low and no hot progress is re-logged.
func logPhaseTiming(task *store.Task, phase string, started time.Time, fields ...any) {
	slog.Info("engine phase timing", phaseTimingAttrs(task, phase, started, fields...)...)
}
