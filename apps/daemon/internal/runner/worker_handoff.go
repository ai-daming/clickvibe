package runner

import (
	"encoding/json"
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

// maxDeliveredWorkerRuns bounds one wake's exact-run list. Every pair beyond
// the bound stays readable through its own result payload; the wake reports
// the truncation instead of growing with the batch.
const maxDeliveredWorkerRuns = 64

// workerRunRef is one exact (worker, run) pair. The pair is the sole
// authority for associating a wake's advisory metadata with a managed run:
// metadata that cannot name the pair stays unlabeled.
type workerRunRef struct {
	WorkerID string `json:"worker_id"`
	RunID    int64  `json:"run_id"`
}

// deliveredWorkerRuns returns the deduplicated exact (worker, run) pairs
// carried by this delivery's terminal Worker events, in delivery order.
// Lenient decode keeps historical payloads without run_id compatible: they
// contribute no pair, so legacy execution history is never relabeled as
// belonging to a newer turn.
func deliveredWorkerRuns(messages []store.ActorMessage) ([]workerRunRef, bool) {
	runs := make([]workerRunRef, 0, len(messages))
	seen := make(map[workerRunRef]bool, len(messages))
	truncated := false
	for _, message := range messages {
		if message.FromActorID == "" || !workerResultKinds[message.Kind] {
			continue
		}
		var payload struct {
			RunID int64 `json:"run_id"`
		}
		if json.Unmarshal(message.Payload, &payload) != nil || payload.RunID <= 0 {
			continue
		}
		run := workerRunRef{WorkerID: message.FromActorID, RunID: payload.RunID}
		if seen[run] {
			continue
		}
		seen[run] = true
		if len(runs) == maxDeliveredWorkerRuns {
			truncated = true
			break
		}
		runs = append(runs, run)
	}
	if len(runs) == 0 {
		return nil, truncated
	}
	return runs, truncated
}

// workerHandoffGuidance renders the Lead instructions for bounded completion
// results and exact managed log reads while the log root is reachable. It is
// appended near dispatch, once per wake that carries Worker result events, and
// explains how to read the full evidence by exact run and how to use a
// verification advisory when present.
func workerHandoffGuidance(messages []store.ActorMessage) string {
	return workerHandoffGuidanceFor(messages, false)
}

// workerHandoffGuidanceFor selects the Lead instructions for a wake carrying
// Worker result events from the one shared handoff recovery decision: while
// the log root is reachable it keeps the executable guidance for the locators
// the delivery actually carries — exact-run reads and paging only when some
// event supplied a run, reference reads whenever managed records exist — and
// once the classified root failure was observed by any applicable discovery or
// resolution sub-read of the same delivery, it renders only the recovery for
// the root itself, so no prose can direct a read, listing or fresh rerun
// against the same unreachable root.
func workerHandoffGuidanceFor(messages []store.ActorMessage, rootUnavailable bool) string {
	hasResult := false
	runs, _ := deliveredWorkerRuns(messages)
	for _, message := range messages {
		if workerResultKinds[message.Kind] {
			hasResult = true
			break
		}
	}
	if !hasResult {
		return ""
	}
	if rootUnavailable {
		return "\n\n" + workerHandoffRootUnavailableGuidance
	}
	if len(runs) == 0 {
		return "\n\n" + workerHandoffLegacyGuidanceText
	}
	return "\n\n" + workerHandoffGuidanceText
}

// workerHandoffLegacyGuidanceText serves historical deliveries whose events
// predate run_id: no exact-run log read or paging is directed, because no
// event supplied a locator to read with. Managed references in the records
// stay readable by their explicit reference, and the binding and reuse
// contract is unchanged.
const workerHandoffLegacyGuidanceText = "Worker result handoff: result summaries are bounded; this delivery carries no exact run locator, so history stays " +
	"attributed only by its own records. Retained artifact references stay readable by their explicit reference with " +
	"cv-worker artifact-get --ref REF --offset BYTES --length BYTES. A pass record is reusable proof only when the advisory applicability is " +
	"matches_current_head and the entry evidence holds: a managed reference needs artifact_status ok, while a legacy or absent artifact_index keeps " +
	"the recorded binding and pass result as proof. A missing or invalid entry stays unproven even when bound to the current HEAD, and a reference " +
	"reported as belonging to another task or bound to another worker is never reusable for this task. " +
	"Rerun anything stale, unbound, failed or unproven in a fresh Worker turn on the current candidate before integrating, " +
	"or keep the evidence missing when a rerun is blocked."

// workerHandoffRootUnavailableGuidance replaces the read, paging and rerun
// handoff whenever the shared decision observed the classified root failure:
// an exact-run log read, a retained-artifact read or listing, and a fresh
// evidence rerun all resolve through the same unreachable root, so the wake
// offers only the recovery for the root itself — restoring it along its
// configuration or access path — or keeping the evidence missing until then.
// Exact identifiers stay metadata: the wake never invents a locator for an
// event that carries none, and a managed reference stays unproven until the
// root is back while a legacy or absent artifact_index keeps its recorded
// binding and pass result.
const workerHandoffRootUnavailableGuidance = "Worker result handoff: result summaries are bounded; the full evidence stays in the managed run log, " +
	"but the task log root is unreachable, so no exact-run log read, retained-artifact read or listing against it can succeed right now. " +
	"The run_id and log_path in each result payload and every retained or recorded reference stay readable as text and resolve to evidence only once the log root is back. " +
	"Restore the log root along its configuration or access path with the daemon owner, or keep the evidence missing until it is available. " +
	"A managed reference stays unproven until then even when bound to the current HEAD, while a legacy or absent artifact_index keeps its recorded binding and pass result."

const workerHandoffGuidanceText = "Worker result handoff: result summaries are bounded; read the full evidence of one run exactly with " +
	"cv-worker logs WORKER_ID --run-id RUN_ID (add --raw --offset BYTES to page the original NDJSON in bounded chunks). " +
	"Use the run_id and log_path from the result payload; a run stays readable after the Worker closes or newer runs finish. " +
	"If that exact read or the verification advisory reports an entry missing or invalid, stop retrying the ended turn: " +
	"rerun the execution in a fresh Worker turn on the current candidate, or keep the evidence missing when a rerun is blocked. " +
	"Retained artifacts surface as advisory references only: read them by exact reference with cv-worker artifact-get --ref REF --offset BYTES --length BYTES. " +
	"A pass record is reusable proof only when the advisory applicability is matches_current_head and the entry evidence holds: " +
	"a managed reference needs artifact_status ok, while a legacy or absent artifact_index keeps the recorded binding and pass result as proof. " +
	"A missing or invalid entry stays unproven even when bound to the current HEAD, and a reference reported as belonging to " +
	"another task or bound to another worker is never reusable for this task. " +
	"Rerun anything stale, unbound, failed or unproven in a fresh Worker turn on the current candidate before integrating."
