package runner

import (
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// The Lead wake prompt embeds every Worker result payload verbatim, so each
// payload renders a bounded, single-line result or a phase-specific redacted
// failure diagnostic. The full terminal text stays in the managed run log and
// the persisted run summary, which the payload references by its exact run_id
// and log_path.
const workerHandoffLimit = failureSummaryLimit

// workerHandoffSummary renders the concise Lead-facing result for one terminal
// Worker turn. Failures and stalls render as a single-line, redacted,
// length-bounded diagnostic named for the phase that failed; successful turns
// fold the terminal text to one bounded line. The source event text is never
// truncated here as the only copy: the raw run log and the persisted run
// summary retain the full evidence.
func workerHandoffSummary(action string, changesFailed bool, event SessionEvent) string {
	if event.Err == nil && !event.Aborted {
		return workerHandoffResult(event.Text)
	}
	return failureSummary(workerHandoffCause(workerHandoffPhase(action, changesFailed, event), event))
}

// workerHandoffPhase names the phase that produced a failed, aborted or
// stalled terminal event. The change-scan failure is named at its source so
// the Lead can tell a scope accounting failure from a backend failure.
func workerHandoffPhase(action string, changesFailed bool, event SessionEvent) string {
	if changesFailed {
		return "Worker change scan failed"
	}
	switch action {
	case "worker_stalled":
		return "Worker watchdog stall"
	case "worker_aborted", "aborted":
		return "Worker turn aborted"
	case "cleanup_failed":
		return "Worker worktree cleanup failed"
	}
	if event.Err == nil {
		return "Worker turn aborted"
	}
	return "Worker turn failed"
}

// workerHandoffCause joins a phase label with its diagnostic unless the
// diagnostic already names that phase.
func workerHandoffCause(phase string, event SessionEvent) string {
	detail := event.Text
	if event.Err != nil {
		detail = event.Err.Error()
	}
	detail = strings.TrimSpace(detail)
	if strings.HasPrefix(strings.ToLower(detail), strings.ToLower(phase)) {
		return detail
	}
	return phase + ": " + detail
}

// workerHandoffResult folds a successful terminal text to one bounded line.
func workerHandoffResult(text string) string {
	line := strings.Join(strings.Fields(shortActorSummary(text)), " ")
	runes := []rune(line)
	if len(runes) > workerHandoffLimit {
		return string(runes[:workerHandoffLimit]) + "..."
	}
	return line
}

// workerResultKinds are the mailbox kinds that carry a terminal Worker result
// payload for the Lead.
var workerResultKinds = map[string]bool{
	"worker_finished": true,
	"worker_failed":   true,
	"worker_stalled":  true,
}

// workerHandoffGuidance renders the Lead instructions for bounded completion
// results and exact managed log reads. It is appended near dispatch, once per
// wake that carries Worker result events, and explains how to read the full
// evidence by exact run and how to use a verification advisory when present.
func workerHandoffGuidance(messages []store.ActorMessage) string {
	for _, message := range messages {
		if workerResultKinds[message.Kind] {
			return "\n\n" + workerHandoffGuidanceText
		}
	}
	return ""
}

const workerHandoffGuidanceText = "Worker result handoff: result summaries are bounded; read the full evidence of one run exactly with " +
	"cv-worker logs WORKER_ID --run-id RUN_ID (add --raw --offset BYTES to page the original NDJSON in bounded chunks). " +
	"Use the run_id and log_path from the result payload; a run stays readable after the Worker closes or newer runs finish. " +
	"When a Worker verification advisory lists records for a finished Worker, reuse pass records bound to the current HEAD, " +
	"and rerun anything stale, unbound or failed before integrating."
