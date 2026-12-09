package runner

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestSessionEventEmittedAtStampedOnEmit(t *testing.T) {
	d := newStdioDriver(CLI{}, SessionConfig{}, nil)
	base := time.Now()
	d.emitLocal(SessionEvent{Kind: SessionActivity})
	d.queueMu.Lock()
	got := d.queue
	d.queue = nil
	d.queueMu.Unlock()
	if len(got) != 1 {
		t.Fatalf("queued %d events, want 1", len(got))
	}
	if got[0].EmittedAt.Before(base.Add(-time.Second)) || got[0].EmittedAt.After(time.Now().Add(time.Second)) {
		t.Fatalf("EmittedAt %v not near %v", got[0].EmittedAt, base)
	}
	// emit delegates to emitLocal, so both paths stamp the same field.
	d.transport = nil
	d.emit(SessionEvent{Kind: SessionTurnStarted})
	d.queueMu.Lock()
	stamped := len(d.queue) == 1 && !d.queue[0].EmittedAt.IsZero()
	d.queue = nil
	d.queueMu.Unlock()
	if !stamped {
		t.Fatal("emit did not stamp EmittedAt")
	}
}

func TestProviderContentClassification(t *testing.T) {
	// Deterministic allowlist of known content-bearing trace types:
	// text/thought chunks and code tool calls.
	content := []string{"message", "thinking", "bash", "file_read", "file_edit"}
	for _, typ := range content {
		ev := SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{Type: typ}}
		if !isProviderContent(ev) {
			t.Errorf("type %q should be provider content", typ)
		}
	}

	// Generic turn class, terminal result summaries, diagnostics,
	// rate-limit/waiting notices, empty-item and item.started handshakes
	// and transport metadata are never content; unknown types do not
	// enter the allowlist either.
	for _, typ := range []string{"", "turn", "result", "stderr", "waiting", "system", "transport_notice", "item.started", "item.completed", "reviewer_takeover", "someting_unknown"} {
		ev := SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{Type: typ}}
		if isProviderContent(ev) {
			t.Errorf("type %q should not be provider content", typ)
		}
	}
	// Empty item/started start actions never count as content, even when
	// their trace type is a known content type like message or thinking.
	for _, typ := range []string{"message", "thinking"} {
		ev := SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{Type: typ, Action: "item/started"}}
		if isProviderContent(ev) {
			t.Errorf("item/started %s handshake must not count as provider content", typ)
		}
	}
	// Terminal results are never content, whatever their action claims.
	if isProviderContent(SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{Type: "result", Action: "item/agentMessage/delta"}}) {
		t.Error("terminal result must never count as provider content")
	}
	// Known streaming content actions count even under the generic turn class.
	for _, action := range []string{"item/agentMessage/delta", "content_block_delta", "agent_message_chunk"} {
		ev := SessionEvent{Kind: SessionActivity, Trace: runlog.Entry{Type: "turn", Action: action}}
		if !isProviderContent(ev) {
			t.Errorf("content action %q should be provider content", action)
		}
	}
	// Lifecycle events are never content.
	if isProviderContent(SessionEvent{Kind: SessionProcessStarted}) ||
		isProviderContent(SessionEvent{Kind: SessionTurnStarted}) {
		t.Error("lifecycle events must not count as provider content")
	}
}

func TestTurnTimingAccumulatesOncePerTurn(t *testing.T) {
	turnStart := time.Now().Add(-2 * time.Hour)
	tt := newTurnTiming("task-1", "worker-a", 42, "codex", "worker", "steer")
	tt.TurnStartedAt = turnStart

	// An event without EmittedAt leaves its timestamp unavailable.
	tt.observeEvent(SessionEvent{Kind: SessionProcessStarted})
	if !tt.ProcessStartedAt.IsZero() {
		t.Fatal("absent EmittedAt must leave process start unavailable")
	}
	// Process start uses the driver-stamped EmittedAt.
	processEmitted := turnStart.Add(150 * time.Millisecond)
	tt.observeEvent(SessionEvent{Kind: SessionProcessStarted, EmittedAt: processEmitted})
	if !tt.ProcessStartedAt.Equal(processEmitted) {
		t.Fatalf("process start %v should be the event EmittedAt %v", tt.ProcessStartedAt, processEmitted)
	}
	// Handshake/waiting notices do not open the content window.
	tt.observeEvent(SessionEvent{Kind: SessionActivity, EmittedAt: processEmitted.Add(time.Second), Trace: runlog.Entry{Type: "waiting"}})
	if !tt.FirstContentAt.IsZero() {
		t.Fatal("handshake/waiting events must not open the content window")
	}

	// First actual provider content uses the observed EmittedAt.
	emitted := turnStart.Add(time.Hour)
	tt.observeEvent(SessionEvent{Kind: SessionActivity, EmittedAt: emitted, Trace: runlog.Entry{Type: "message"}})
	if !tt.FirstContentAt.Equal(emitted) {
		t.Fatalf("first content %v should be the observed EmittedAt %v", tt.FirstContentAt, emitted)
	}

	// Real runlog TraceTiming reports accumulate separately per write type.
	tt.observeTrace(runlog.TraceTiming{RawWrite: 3 * time.Millisecond, RawWriteAttempted: true})
	tt.observeTrace(runlog.TraceTiming{ProgressWrite: 2 * time.Millisecond, ProgressWriteAttempted: true})
	tt.observeTrace(runlog.TraceTiming{RawWrite: time.Millisecond, RawWriteAttempted: true, ProgressWrite: time.Millisecond, ProgressWriteAttempted: true})
	if tt.RawWrite != 4*time.Millisecond || tt.ProgressWrite != 3*time.Millisecond {
		t.Fatalf("raw=%v progress=%v", tt.RawWrite, tt.ProgressWrite)
	}
	if tt.RawWriteAttempts != 2 || tt.ProgressWriteAttempts != 2 {
		t.Fatalf("attempts raw=%d progress=%d", tt.RawWriteAttempts, tt.ProgressWriteAttempts)
	}

	tt.ChangesDuration = 7 * time.Millisecond
	tt.StoreTxDuration = 11 * time.Millisecond
	tt.FinishDuration = 5 * time.Millisecond

	// Counts: four events observed (one without EmittedAt), only one was
	// content.
	if tt.EventsObserved != 4 || tt.ContentEvents != 1 {
		t.Fatalf("counts events=%d content=%d, want 4/1", tt.EventsObserved, tt.ContentEvents)
	}

	// The report emits exactly one slog.Info line per turn carrying
	// identifiers and numerics only, never content.
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	tt.report()
	tt.report()
	slog.SetDefault(prev)
	out := buf.String()
	if lines := strings.Count(out, "\n"); lines != 1 {
		t.Fatalf("report produced %d log lines, want 1: %s", lines, out)
	}
	for _, want := range []string{
		`msg="controller turn timing"`, `task=task-1`, `actor=worker-a`, `turn=42`, `role=worker`,
		`content_events=1`, `raw_write_ms=4`, `progress_write_ms=3`, `store_tx_ms=11`,
		`worker_changes_ms=7`, `raw_finish_sync_ms=5`, `terminal_queue_wait_ms=-1`, `lead_wake_message_id=0`,
		`turn_start_to_process_ms=150`, `turn_start_to_first_provider_ms=3600000`, `process_to_first_provider_ms=3599850`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log line missing %s: %s", want, out)
		}
	}
	// The privacy check inspects actual payload-carrying fields, not the
	// identifier field lead_wake_message_id, which is a required name.
	for _, payloadField := range []string{"text=", "detail=", "summary="} {
		if strings.Contains(out, payloadField) {
			t.Errorf("log line must carry no turn content payload (%s): %s", payloadField, out)
		}
	}
}

func TestLeadWakeOnlyForWorkerResultMailbox(t *testing.T) {
	now := time.Now()
	pending := []store.ActorMessage{
		{Kind: "human_reply", CreatedAt: now.Add(-time.Hour)},
		{Kind: "system_nudge", CreatedAt: now.Add(-30 * time.Minute)},
	}
	if _, ok := newestWorkerResultAfter(pending, 0); ok {
		t.Fatal("dirty mailbox without worker result must not cause a wake mark")
	}

	tt := newTurnTiming("task-1", "lead", 7, "codex", "lead", "mailbox")
	tt.markLeadWake(time.Time{}, time.Time{}, 0)
	if tt.LeadWakeDelay != 0 || tt.LeadWakeMessageID != 0 {
		t.Fatal("zero times must not produce a wake delay", tt.LeadWakeDelay)
	}

	pending = append(pending,
		store.ActorMessage{ID: 11, Kind: "worker_finished", CreatedAt: now.Add(-5 * time.Minute)},
		store.ActorMessage{ID: 14, Kind: "worker_failed", CreatedAt: now.Add(-2 * time.Minute)},
	)
	// The newest worker result above the cursor is picked.
	msg, ok := newestWorkerResultAfter(pending, 0)
	if !ok || msg.ID != 14 {
		t.Fatalf("newest worker result = %+v, want ID 14", msg)
	}
	dispatched := now
	tt.markLeadWake(dispatched, msg.CreatedAt, msg.ID)
	if tt.LeadWakeDelay < 2*time.Minute-time.Second || tt.LeadWakeDelay > 5*time.Minute {
		t.Fatalf("lead wake delay %v not in expected range", tt.LeadWakeDelay)
	}
	if tt.LeadWakeMessageID != 14 {
		t.Fatalf("lead wake message ID = %d, want 14", tt.LeadWakeMessageID)
	}
}

func TestLeadWakeCursorPreventsDuplicate(t *testing.T) {
	now := time.Now()
	pending := []store.ActorMessage{
		{ID: 11, Kind: "worker_finished", CreatedAt: now.Add(-5 * time.Minute)},
		{ID: 14, Kind: "worker_failed", CreatedAt: now.Add(-2 * time.Minute)},
	}
	msg, ok := newestWorkerResultAfter(pending, 11)
	if !ok || msg.ID != 14 {
		t.Fatalf("cursor 11 must pick only ID 14, got %+v ok=%v", msg, ok)
	}
	if _, ok := newestWorkerResultAfter(pending, 14); ok {
		t.Fatal("cursor at newest ID must not re-time the same result")
	}
	// Unrelated kinds never bypass the cursor.
	if _, ok := newestWorkerResultAfter([]store.ActorMessage{{ID: 20, Kind: "human_reply"}}, 14); ok {
		t.Fatal("non-worker-result mailbox must not be timed")
	}
}

func TestTerminalQueueWaitMeasuredFromEmittedAt(t *testing.T) {
	// Observed real zero wait stays zero.
	zero := newTurnTiming("task-1", "worker-a", 42, "codex", "worker", "turn_finished")
	zero.TerminalQueueMeasured = true
	if got := zero.terminalQueueWaitMS(); got != 0 {
		t.Fatalf("observed zero wait = %d, want 0", got)
	}
	// No SessionTurnFinished signal at all reports unavailable (-1).
	absent := newTurnTiming("task-1", "worker-a", 42, "codex", "worker", "steer")
	if got := absent.terminalQueueWaitMS(); got != -1 {
		t.Fatalf("absent signal wait = %d, want -1", got)
	}
	// A zero EmittedAt marks the signal observed but the window unavailable.
	unavailable := newTurnTiming("task-1", "worker-a", 42, "codex", "worker", "turn_finished")
	unavailable.TerminalQueueMeasured = true
	unavailable.TerminalQueueWait = 0
	if got := unavailable.terminalQueueWaitMS(); got != 0 {
		t.Fatalf("measured-flag wait = %d, want 0", got)
	}
	// A real observed wait lands in a sane range and reports as milliseconds.
	measured := newTurnTiming("task-1", "worker-a", 42, "codex", "worker", "turn_finished")
	emitted := time.Now().Add(-50 * time.Millisecond)
	measured.TerminalQueueMeasured = true
	measured.TerminalQueueWait = time.Since(emitted)
	if measured.TerminalQueueWait <= 0 || measured.TerminalQueueWait > time.Second {
		t.Fatalf("terminal queue wait %v not in expected range", measured.TerminalQueueWait)
	}
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	measured.report()
	slog.SetDefault(prev)
	out := buf.String()
	if !strings.Contains(out, "terminal_queue_wait_ms=") || strings.Contains(out, "terminal_queue_wait_ms=-1") {
		t.Fatalf("report missing measured wait: %s", out)
	}
}
