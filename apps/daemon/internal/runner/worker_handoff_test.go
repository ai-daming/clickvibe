package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// TestWorkerHandoffSummaryBoundsSuccessResult pins the issue #425 bound: a
// successful terminal text renders as one bounded, valid single line, while
// the truncation never splits a UTF-8 rune.
func TestWorkerHandoffSummaryBoundsSuccessResult(t *testing.T) {
	text := strings.Repeat("结果段落。", 400) + "final-marker"
	summary := workerHandoffSummary("", false, SessionEvent{Text: text})
	runes := []rune(summary)
	if len(runes) > workerHandoffLimit+len("...") {
		t.Fatalf("success summary exceeded the %d-rune bound with %d runes", workerHandoffLimit, len(runes))
	}
	if !utf8.ValidString(summary) {
		t.Fatal("success summary split a UTF-8 sequence")
	}
	if strings.ContainsAny(summary, "\n\r\t") || strings.ContainsFunc(summary, func(r rune) bool { return r < 0x20 && r != ' ' }) {
		t.Fatalf("success summary kept control characters: %q", summary)
	}
	if !strings.HasPrefix(summary, "结果段落。") || !strings.HasSuffix(summary, "...") {
		t.Fatalf("unexpected truncation shape: %q", summary)
	}
	if strings.Contains(summary, "final-marker") {
		t.Fatal("bounded summary retained the unbounded tail")
	}
	short := workerHandoffSummary("", false, SessionEvent{Text: "  folded\tshort\nresult  "})
	if short != "folded short result" {
		t.Fatalf("short result was not folded to one line: %q", short)
	}
}

// TestWorkerHandoffSummaryFailurePhases pins the phase-specific, redacted,
// bounded failure diagnostics for every terminal failure branch, including
// the credential redaction and single-line folding.
func TestWorkerHandoffSummaryFailurePhases(t *testing.T) {
	const secret = "ghp_fixtureSecretToken123456789"
	for _, tc := range []struct {
		name          string
		action        string
		changesFailed bool
		event         SessionEvent
		wantPhase     string
	}{
		{"backend failure", "worker_failed", false, SessionEvent{Err: errors.New("boom\n" + secret + " tail")}, "Worker turn failed:"},
		{"change scan failure", "worker_failed", true, SessionEvent{Err: errors.New("scan boom\n" + secret)}, "Worker change scan failed:"},
		{"watchdog stall", "worker_stalled", false, SessionEvent{Aborted: true, Text: "worker emitted no activity for 10m0s"}, "Worker watchdog stall:"},
		{"cleanup failure", "cleanup_failed", false, SessionEvent{Aborted: true, Err: errors.New("rm failed\n" + secret)}, "Worker worktree cleanup failed:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			summary := workerHandoffSummary(tc.action, tc.changesFailed, tc.event)
			if !strings.Contains(summary, tc.wantPhase) {
				t.Fatalf("summary lost the phase %q: %q", tc.wantPhase, summary)
			}
			if strings.Contains(summary, secret) {
				t.Fatalf("summary leaked the credential: %q", summary)
			}
			if strings.ContainsAny(summary, "\n\r") {
				t.Fatalf("summary is not single-line: %q", summary)
			}
			if runes := len([]rune(summary)); runes > workerHandoffLimit+len("...") {
				t.Fatalf("summary exceeded the %d-rune bound with %d runes", workerHandoffLimit, runes)
			}
			if !utf8.ValidString(summary) {
				t.Fatal("summary split a UTF-8 sequence")
			}
		})
	}
	// The abort branch keeps the explicit stop reason as the whole summary
	// instead of prefixing the identical phase a second time.
	if got := workerHandoffSummary("aborted", false, SessionEvent{Aborted: true, Text: "worker turn aborted"}); got != "worker turn aborted" {
		t.Fatalf("abort summary duplicated the phase: %q", got)
	}
}

// TestWorkerHandoffGuidanceOnlyForResultEvents pins the near-dispatch guidance:
// it appears exactly once for wakes carrying Worker result events, names the
// exact-run read, raw paging and the verification advisory, and stays absent
// otherwise.
func TestWorkerHandoffGuidanceOnlyForResultEvents(t *testing.T) {
	if guidance := workerHandoffGuidance([]store.ActorMessage{{Kind: "steer"}, {Kind: "human_reply"}}); guidance != "" {
		t.Fatalf("guidance appeared without a Worker result event: %q", guidance)
	}
	for _, kind := range []string{"worker_finished", "worker_failed", "worker_stalled"} {
		guidance := workerHandoffGuidance([]store.ActorMessage{{Kind: "steer"}, {Kind: kind}})
		if guidance == "" {
			t.Fatalf("guidance missing for %s", kind)
		}
		if !strings.HasPrefix(guidance, "\n\n") || strings.Contains(guidance, "\r") {
			t.Fatalf("guidance shape: %q", guidance)
		}
		for _, want := range []string{"--run-id", "--raw --offset", "run_id", "log_path", "verification advisory", "cv-worker logs WORKER_ID"} {
			if !strings.Contains(guidance, want) {
				t.Fatalf("guidance missing %q: %s", want, guidance)
			}
		}
		if runes := len([]rune(guidance)); runes > 1024 {
			t.Fatalf("guidance grew to %d runes", runes)
		}
	}
}

// TestDeliveredWorkerRunsKeepsExactPairs pins the exact-run collection of one
// delivery: deduplicated (worker, run) pairs in delivery order, lenient
// decode of legacy payloads without run_id, and a bounded truncation marker.
func TestDeliveredWorkerRunsKeepsExactPairs(t *testing.T) {
	runs, truncated := deliveredWorkerRuns([]store.ActorMessage{
		{ID: 1, Kind: "steer", FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":99}`)},
		{ID: 2, Kind: "worker_finished", FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":5}`)},
		{ID: 3, Kind: "worker_finished", FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":7}`)},
		{ID: 4, Kind: "worker_finished", FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":7}`)},
		{ID: 5, Kind: "worker_failed", FromActorID: "w-2", Payload: json.RawMessage(`{"run_id":9}`)},
		// Legacy payload without run_id: contributes no pair, never a
		// relabel of history to a newer turn.
		{ID: 6, Kind: "worker_stalled", FromActorID: "w-3", Payload: json.RawMessage(`{"worker_id":"w-3"}`)},
		{ID: 7, Kind: "worker_failed", FromActorID: "w-4", Payload: json.RawMessage(`{not json}`)},
	})
	if truncated {
		t.Fatalf("small batch reported truncation")
	}
	want := []workerRunRef{{"w-1", 5}, {"w-1", 7}, {"w-2", 9}}
	if !slices.Equal(runs, want) {
		t.Fatalf("delivered runs: %+v, want %+v", runs, want)
	}
	// An empty or result-free delivery has no runs.
	if runs, _ := deliveredWorkerRuns(nil); runs != nil {
		t.Fatalf("empty delivery: %+v", runs)
	}
	// The list is bounded; the marker reports the remainder instead of
	// growing the wake with the batch.
	var many []store.ActorMessage
	for i := 0; i < maxDeliveredWorkerRuns+1; i++ {
		many = append(many, store.ActorMessage{ID: int64(100 + i), Kind: "worker_finished",
			FromActorID: "w-1", Payload: json.RawMessage(fmt.Sprintf(`{"run_id":%d}`, i+1))})
	}
	runs, truncated = deliveredWorkerRuns(many)
	if !truncated || len(runs) != maxDeliveredWorkerRuns {
		t.Fatalf("bounded list: %d runs truncated=%t", len(runs), truncated)
	}
}
