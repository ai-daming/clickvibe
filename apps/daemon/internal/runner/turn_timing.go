package runner

import (
	"log/slog"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// providerContentTypes is the deterministic allowlist of trace entry types
// that carry actual provider content: known text/thought chunks and code
// tool calls. Empty item/started handshake actions are rejected explicitly
// before this lookup. Everything else — the generic "turn" class, terminal
// result summaries, stderr diagnostics, waiting/rate-limit notices, empty
// item.started handshakes and transport metadata — never counts as content.
var providerContentTypes = map[string]bool{
	"message":   true,
	"thinking":  true,
	"bash":      true,
	"file_read": true,
	"file_edit": true,
}

// providerContentActions are trace actions known to carry streaming provider
// content even when the entry keeps the generic "turn" type: Codex message
// deltas and ACP/pi text chunk updates. Terminal results are never listed.
var providerContentActions = map[string]bool{
	"item/reasoning/summaryTextDelta": true,
	"item/agentMessage/delta":         true,
	"content_block_delta":             true,
	"agent_message_chunk":             true,
}

// emptyStartActions are handshake-only actions whose entries carry no
// provider content yet; their type alone must never open the content window.
var emptyStartActions = map[string]bool{
	"account/rateLimits/updated": true,
	"item/started":               true,
}

// turnTiming accumulates controller hot-path timings for exactly one turn.
// It only ever records identifiers, timestamps, durations and counts; turn
// content never enters the timing report, which is one slog.Info line at
// turn completion — no persisted events and no raw content.
type turnTiming struct {
	TaskID  string
	ActorID string
	TurnID  int64
	Backend string
	Role    string
	Trigger string

	// TurnStartedAt is the durable ActorTurn.StartedAt recorded when the
	// turn transaction commits, the anchor for the turn-start windows.
	TurnStartedAt time.Time
	// ProcessStartedAt and FirstContentAt are taken from the driver-stamped
	// event.EmittedAt, not the controller receipt time. Zero means the
	// timestamp was absent on the event and the window is unavailable.
	ProcessStartedAt  time.Time
	FirstContentAt    time.Time
	TerminalQueueWait time.Duration
	// TerminalQueueMeasured records that a SessionTurnFinished event was
	// observed, so an absent EmittedAt can be reported as unavailable (-1)
	// while an observed zero wait stays zero.
	TerminalQueueMeasured bool

	// ChangesDuration is WorkerChanges' own duration; StoreTxDuration is
	// the finishTurn Store.Change transaction; FinishDuration is the
	// raw log finish/sync. Each is measured separately.
	ChangesDuration time.Duration
	StoreTxDuration time.Duration
	FinishDuration  time.Duration
	LeadWakeDelay   time.Duration
	// LeadWakeMessageID is the mailbox message ID the wake was correlated
	// against; zero when no worker result was dispatched.
	LeadWakeMessageID int64

	// RawWrite and ProgressWrite accumulate the runlog-reported raw-file
	// append and SQLite progress write durations across all traced entries
	// of the turn, collected via runlog.WithTraceObserver.
	RawWrite              time.Duration
	ProgressWrite         time.Duration
	RawWriteAttempts      int
	ProgressWriteAttempts int

	EventsObserved int
	ContentEvents  int

	reported bool
}

func newTurnTiming(taskID, actorID string, turnID int64, backend, role, trigger string) *turnTiming {
	return &turnTiming{TaskID: taskID, ActorID: actorID, TurnID: turnID, Backend: backend, Role: role, Trigger: trigger}
}

// observeEvent records a session event using its driver-stamped EmittedAt
// as the sole source for process-start and first-provider timestamps. A
// zero EmittedAt leaves the corresponding timestamp unavailable.
func (t *turnTiming) observeEvent(event SessionEvent) {
	if t == nil {
		return
	}
	t.EventsObserved++
	switch event.Kind {
	case SessionProcessStarted:
		if event.EmittedAt.IsZero() {
			return
		}
		if t.ProcessStartedAt.IsZero() {
			t.ProcessStartedAt = event.EmittedAt
		}
		return
	case SessionActivity:
		if !isProviderContent(event) || event.EmittedAt.IsZero() {
			return
		}
		t.ContentEvents++
		if t.FirstContentAt.IsZero() {
			t.FirstContentAt = event.EmittedAt
		}
	default:
		return
	}
}

// isProviderContent reports whether an activity event carries actual
// provider content: empty start handshakes and terminal results are
// rejected explicitly, known streaming content actions are accepted even
// under the generic turn class, and the rest is decided by the
// deterministic type allowlist.
func isProviderContent(event SessionEvent) bool {
	if event.Kind != SessionActivity {
		return false
	}
	if event.Trace.Type == "result" || emptyStartActions[event.Trace.Action] {
		return false
	}
	return providerContentActions[event.Trace.Action] || providerContentTypes[event.Trace.Type]
}

// observeTrace accumulates one runlog TraceTiming reported by the writer
// for a single traced entry via runlog.WithTraceObserver.
func (t *turnTiming) observeTrace(timing runlog.TraceTiming) {
	if t == nil {
		return
	}
	t.RawWrite += timing.RawWrite
	t.ProgressWrite += timing.ProgressWrite
	if timing.RawWriteAttempted {
		t.RawWriteAttempts++
	}
	if timing.ProgressWriteAttempted {
		t.ProgressWriteAttempts++
	}
}

// markLeadWake records the Lead wake delay for a dispatched worker result:
// the interval between the controller capturing the dispatch of a Lead
// mailbox carrying an actual worker_finished/worker_failed item and the
// delivery succeeding. This is one correlated observed mailbox dispatch,
// not a provider wake.
func (t *turnTiming) markLeadWake(dispatchedAt, enqueuedAt time.Time, messageID int64) {
	if t == nil || dispatchedAt.IsZero() || enqueuedAt.IsZero() {
		return
	}
	if dispatchedAt.After(enqueuedAt) {
		t.LeadWakeDelay = dispatchedAt.Sub(enqueuedAt)
	}
	t.LeadWakeMessageID = messageID
}

// newestWorkerResultAfter returns the newest actual
// worker_finished/worker_failed mailbox item with an ID greater than the
// given cursor, or false when no un-timed worker result is present.
func newestWorkerResultAfter(pending []store.ActorMessage, afterID int64) (store.ActorMessage, bool) {
	var newest store.ActorMessage
	for _, m := range pending {
		if m.Kind != "worker_finished" && m.Kind != "worker_failed" {
			continue
		}
		if m.ID <= afterID {
			continue
		}
		if newest.ID == 0 || m.ID > newest.ID {
			newest = m
		}
	}
	return newest, newest.ID != 0
}

// report emits the accumulated timing exactly once per turn as a single
// slog.Info line carrying identifiers, durations and counts only. It is
// nil-safe and idempotent; nothing is persisted.
func (t *turnTiming) report() {
	if t == nil || t.reported {
		return
	}
	t.reported = true
	slog.Info("controller turn timing",
		"task", t.TaskID,
		"actor", t.ActorID,
		"turn", t.TurnID,
		"role", t.Role,
		"backend", t.Backend,
		"trigger", t.Trigger,
		"events_observed", t.EventsObserved,
		"content_events", t.ContentEvents,
		"turn_start_to_process_ms", msSince(t.TurnStartedAt, t.ProcessStartedAt),
		"turn_start_to_first_provider_ms", msSince(t.TurnStartedAt, t.FirstContentAt),
		"process_to_first_provider_ms", msSince(t.ProcessStartedAt, t.FirstContentAt),
		"terminal_queue_wait_ms", t.terminalQueueWaitMS(),
		"worker_changes_ms", t.ChangesDuration.Milliseconds(),
		"store_tx_ms", t.StoreTxDuration.Milliseconds(),
		"raw_finish_sync_ms", t.FinishDuration.Milliseconds(),
		"lead_wake_ms", t.leadWakeMS(),
		"lead_wake_message_id", t.LeadWakeMessageID,
		"raw_write_ms", t.RawWrite.Milliseconds(),
		"progress_write_ms", t.ProgressWrite.Milliseconds(),
		"raw_write_attempts", t.RawWriteAttempts,
		"progress_write_attempts", t.ProgressWriteAttempts,
	)
}

// terminalQueueWaitMS reports the terminal queue wait in milliseconds, or
// -1 when no SessionTurnFinished signal was observed; an observed real zero
// wait stays zero.
func (t *turnTiming) terminalQueueWaitMS() int64 {
	if !t.TerminalQueueMeasured {
		return -1
	}
	return t.TerminalQueueWait.Milliseconds()
}

func (t *turnTiming) leadWakeMS() int64 {
	if t.LeadWakeMessageID == 0 {
		return -1
	}
	return t.LeadWakeDelay.Milliseconds()
}

// msSince returns the interval between two timestamps in whole milliseconds,
// or -1 when either side is unknown (zero), so unavailable windows are never
// mistaken for zero latency.
func msSince(from, to time.Time) int64 {
	if from.IsZero() || to.IsZero() || to.Before(from) {
		return -1
	}
	return to.Sub(from).Milliseconds()
}
