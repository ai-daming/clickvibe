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
// exact-run read, raw paging and the verification advisory — for deliveries
// whose events actually carry a run locator — and stays absent otherwise.
func TestWorkerHandoffGuidanceOnlyForResultEvents(t *testing.T) {
	if guidance := workerHandoffGuidanceFor([]store.ActorMessage{{Kind: "steer"}, {Kind: "human_reply"}}, false); guidance != "" {
		t.Fatalf("guidance appeared without a Worker result event: %q", guidance)
	}
	for _, kind := range []string{"worker_finished", "worker_failed", "worker_stalled"} {
		guidance := workerHandoffGuidanceFor([]store.ActorMessage{{Kind: "steer"}, {Kind: kind, FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":5}`)}}, false)
		if guidance == "" {
			t.Fatalf("guidance missing for %s", kind)
		}
		if !strings.HasPrefix(guidance, "\n\n") || strings.Contains(guidance, "\r") {
			t.Fatalf("guidance shape: %q", guidance)
		}
		for _, want := range []string{"--run-id", "--raw --offset", "run_id", "log_path", "verification advisory", "cv-worker logs WORKER_ID",
			// Binding stays distinct from reusable status; a terminal wake
			// keeps the ended turn's run readable while its managed evidence
			// is intact.
			"stays readable after the Worker closes", "matches_current_head", "artifact_status ok"} {
			if !strings.Contains(guidance, want) {
				t.Fatalf("guidance missing %q: %s", want, guidance)
			}
		}
		if runes := len([]rune(guidance)); runes > 1400 {
			t.Fatalf("guidance grew to %d runes", runes)
		}
	}
}

// TestWorkerHandoffGuidanceKeepsBindingDistinctFromReusableStatus pins the
// reuse contract of the completion/failed/stalled guidance: the positive
// reusable case names both machine statuses, missing or invalid managed
// evidence is never reused from the original ended turn, cross-task and
// worker-mismatch diagnostics preclude reuse, and the offered choices stay
// feasible — a fresh Worker turn rerun on the current candidate, or keeping
// the evidence missing when a rerun is blocked. The contract holds for both
// the exact-run variant and the historical no-locator variant.
func TestWorkerHandoffGuidanceKeepsBindingDistinctFromReusableStatus(t *testing.T) {
	for _, guidance := range [][]string{
		{workerHandoffGuidanceFor([]store.ActorMessage{{Kind: "worker_stalled", Payload: json.RawMessage(`{"run_id":9}`)}}, false)},
		{workerHandoffGuidanceFor([]store.ActorMessage{{Kind: "worker_stalled"}}, false)},
	} {
		guidance := guidance[0]
		for _, want := range []string{
			// Positive reusable case: applicability plus entry evidence, with
			// artifact_status scoped to managed references only.
			"reusable proof only when the advisory applicability is matches_current_head and the entry evidence holds",
			"a managed reference needs artifact_status ok",
			// Legacy and absent indexes keep the recorded binding and the
			// explicit pass result as proof; artifact_status is not demanded of
			// records that carry no managed reference.
			"a legacy or absent artifact_index keeps the recorded binding and pass result as proof",
			"pass result",
			// A current-head binding alone never proves; missing or invalid
			// managed evidence stays unproven.
			"missing or invalid entry stays unproven even when bound to the current HEAD",
			// Cross-task and worker-mismatch diagnostics.
			"belonging to another task", "bound to another worker", "never reusable for this task",
			// Feasible choices instead of retrying the ended turn.
			"fresh Worker turn on the current candidate", "keep the evidence missing when a rerun is blocked",
			// Stale, unbound, failed or unproven executions rerun too.
			"Rerun anything stale, unbound, failed or unproven",
		} {
			if !strings.Contains(guidance, want) {
				t.Fatalf("guidance lost %q: %s", want, guidance)
			}
		}
	}
}

// TestWorkerHandoffLegacyGuidanceNamesAvailableLocatorsOnly pins the locator
// rule for historical deliveries whose events predate run_id: no exact-run
// log read, raw paging or payload locator direction appears, while managed
// references stay readable by their explicit reference and the rerun and
// proof contracts hold. The variants stay keyed on actual delivered pairs, so
// a batch with one located event keeps the full exact-run guidance.
func TestWorkerHandoffLegacyGuidanceNamesAvailableLocatorsOnly(t *testing.T) {
	legacy := workerHandoffGuidanceFor([]store.ActorMessage{
		{Kind: "steer"},
		{Kind: "worker_stalled", FromActorID: "w-3", Payload: json.RawMessage(`{"worker_id":"w-3"}`)},
		{Kind: "worker_failed", FromActorID: "w-4", Payload: json.RawMessage(`{not json}`)},
	}, false)
	for _, banned := range []string{
		"cv-worker logs", "--run-id", "--raw --offset", "run_id", "log_path",
	} {
		if strings.Contains(legacy, banned) {
			t.Fatalf("legacy guidance directs to a missing locator %q: %s", banned, legacy)
		}
	}
	for _, want := range []string{
		"this delivery carries no exact run locator",
		// A managed reference in a historical record stays readable by that
		// explicit reference.
		"cv-worker artifact-get --ref REF --offset BYTES --length BYTES",
		"readable by their explicit reference",
		"matches_current_head", "artifact_status ok",
		"Rerun anything stale", "fresh Worker turn on the current candidate",
		"keep the evidence missing when a rerun is blocked",
	} {
		if !strings.Contains(legacy, want) {
			t.Fatalf("legacy guidance lost %q: %s", want, legacy)
		}
	}
	if runes := len([]rune(legacy)); runes > 1400 {
		t.Fatalf("legacy guidance grew to %d runes", runes)
	}
	// One located event in the same batch restores the exact-run guidance;
	// the root decision still overrides it.
	located := workerHandoffGuidanceFor([]store.ActorMessage{
		{Kind: "worker_stalled", FromActorID: "w-3", Payload: json.RawMessage(`{"worker_id":"w-3"}`)},
		{Kind: "worker_finished", FromActorID: "w-1", Payload: json.RawMessage(`{"run_id":7}`)},
	}, false)
	if !strings.Contains(located, "cv-worker logs WORKER_ID --run-id RUN_ID") ||
		!strings.Contains(located, "--raw --offset") {
		t.Fatalf("batched located event lost the exact-run guidance: %s", located)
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

// TestWorkerHandoffGuidanceTracksRootDecision pins the shared guidance
// selection: the root-unavailable variant renders only for wakes carrying
// Worker result events, offers the recovery for the root itself, never names
// an action that resolves through the unreachable root, keeps exact
// identifiers as metadata and scopes the proof state to managed references.
func TestWorkerHandoffGuidanceTracksRootDecision(t *testing.T) {
	if guidance := workerHandoffGuidanceFor([]store.ActorMessage{{Kind: "steer"}, {Kind: "human_reply"}}, true); guidance != "" {
		t.Fatalf("root guidance appeared without a Worker result event: %q", guidance)
	}
	guidance := workerHandoffGuidanceFor([]store.ActorMessage{{Kind: "worker_failed"}}, true)
	for _, want := range []string{
		"result summaries are bounded",
		"the task log root is unreachable",
		"no exact-run log read, retained-artifact read or listing against it can succeed",
		// Exact identifiers stay metadata without inventing a locator.
		"run_id", "log_path", "stay readable as text",
		"resolve to evidence only once the log root is back",
		// The recovery for the root itself, or keeping evidence missing.
		"Restore the log root along its configuration or access path",
		"keep the evidence missing until it is available",
		// Proof state stays scoped to managed references.
		"A managed reference stays unproven until then even when bound to the current HEAD",
		"a legacy or absent artifact_index keeps its recorded binding and pass result",
	} {
		if !strings.Contains(guidance, want) {
			t.Fatalf("root guidance lost %q: %s", want, guidance)
		}
	}
	for _, banned := range []string{
		"cv-worker", "Rerun anything stale", "rerun the execution", "fresh Worker turn",
	} {
		if strings.Contains(guidance, banned) {
			t.Fatalf("root guidance directs to %q: %s", banned, guidance)
		}
	}
	if body := strings.TrimPrefix(guidance, "\n\n"); strings.ContainsAny(body, "\n\r\t") || !strings.HasPrefix(guidance, "\n\n") {
		t.Fatalf("root guidance is not single-line prose: %q", guidance)
	}
	if runes := len([]rune(guidance)); runes > 1400 {
		t.Fatalf("root guidance grew to %d runes", runes)
	}
	// The reachable-root decision keeps the normal guidance untouched.
	if workerHandoffGuidanceFor([]store.ActorMessage{{Kind: "worker_failed"}}, false) != workerHandoffGuidance([]store.ActorMessage{{Kind: "worker_failed"}}) {
		t.Fatal("reachable-root selection changed the normal guidance")
	}
}
