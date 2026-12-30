package server

// Issue #1085: the runtime capability alert wiring tests. They pin the
// alert lifecycle only — first alert, dedup across unchanged sampling,
// re-alert on a material reason change, recovery clearing plus identical
// recurrence under a fresh per-episode request ID, the no-channel skip,
// routing to serving channels only, the finite retry bound, the no-blind
// -retry rule on unknown outcomes, the propagated bounded send ctx, and
// failure isolation — against the shared wave-1 fact, driven through the
// real sampling round.

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type runtimeAlertRecorder struct {
	projects []string // project of each send attempt
	requests []string // per-episode request ID of each send attempt
	texts    []string
	serves   func(project string) bool
	status   func(ctx context.Context) p.NoticeReceiptStatus
}

func (r *runtimeAlertRecorder) send(ctx context.Context, project, requestID, text string) p.NoticeReceiptStatus {
	r.projects = append(r.projects, project)
	r.requests = append(r.requests, requestID)
	r.texts = append(r.texts, text)
	if r.status != nil {
		return r.status(ctx)
	}
	return p.ReceiptConfirmed
}

func (r *runtimeAlertRecorder) register(s *Server) {
	serves := r.serves
	if serves == nil {
		serves = func(string) bool { return true }
	}
	s.OnRuntimeAlert(serves, r.send)
}

func (r *runtimeAlertRecorder) calls() []string {
	var out []string
	for i, pr := range r.projects {
		out = append(out, pr+"|"+r.requests[i])
	}
	return out
}

// runtimeAlertBlockedEnv builds a project blocked on runtime capability:
// the project default is codex/gpt-x, one Runner is incompatible (claude
// probes only) and the capable Runner is offline.
func runtimeAlertBlockedEnv(t *testing.T, s *Server, goodID, badID string) RuntimeCapabilityFact {
	t.Helper()
	addCapableRunner(t, s, goodID, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	addCapableRunner(t, s, badID, map[string][]string{p.CLIToolClaude: {"claude-y"}})
	s.runnersMu.Lock()
	badRec := s.runners[badID]
	kept := badRec.snap.Capabilities.CLITools[:0]
	for _, tool := range badRec.snap.Capabilities.CLITools {
		if tool.Name == p.CLIToolClaude {
			kept = append(kept, tool)
		}
	}
	badRec.snap.Capabilities.CLITools = kept
	s.runners[badID] = badRec
	s.runnersMu.Unlock()
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	runtimeOfflineRunner(t, s, goodID)
	fact := runtimeFactFor(t, s, "demo")
	if !fact.Blocked {
		t.Fatalf("expected a blocked fact, got %+v", fact)
	}
	return fact
}

// TestRuntimeCapabilityAlertLifecycle1085 walks first alert, unchanged dedup,
// material reason change, recovery clearing, identical recurrence and the
// durable re-arm across repeated rounds. Every episode carries its own
// durable request ID, so an identical mismatch after observed recovery
// alerts again under a provably different provider dedup key.
func TestRuntimeCapabilityAlertLifecycle1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	fact := runtimeAlertBlockedEnv(t, s, goodID, badID)

	rec := &runtimeAlertRecorder{}
	rec.register(s)
	ctx := context.Background()
	s.runtimeAlertRound(ctx)

	if len(rec.projects) != 1 {
		t.Fatalf("first round must send exactly one alert, got %v", rec.calls())
	}
	if rec.projects[0] != "demo" || rec.requests[0] == "" {
		t.Fatalf("first alert identity = %v, want demo with a durable request ID", rec.calls())
	}
	firstEpisode := rec.requests[0]
	if got := s.readRuntimeAlertState("demo"); got.Signature != fact.Signature || got.RequestID != firstEpisode {
		t.Fatalf("journalled episode = %+v, want signature %q with request %q", got, fact.Signature, firstEpisode)
	}
	text := rec.texts[0]
	for _, want := range []string{"demo", "codex / gpt-x", "（离线）", "1111111111111111", "2222222222222222", "未上报 CLI codex"} {
		if !strings.Contains(text, want) {
			t.Fatalf("alert text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "exec-secret") {
		t.Fatalf("alert text leaked a secret:\n%s", text)
	}

	// Same-state repeated sampling: no replay while the episode is armed,
	// and the armed record keeps the confirmed request ID.
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != 1 {
		t.Fatalf("armed episode must not re-alert: %v", rec.calls())
	}
	if got := s.readRuntimeAlertState("demo"); got.RequestID != firstEpisode || got.ArmedAt == "" {
		t.Fatalf("armed episode = %+v, want request %q kept and armed", got, firstEpisode)
	}

	// A material reason change (the incompatible Runner now reports a
	// concluded sandbox-refused codex probe instead of no codex probe at
	// all) yields a new signature and exactly one further alert under its
	// own fresh request ID.
	s.runnersMu.Lock()
	badRec := s.runners[badID]
	badRec.snap.Capabilities.CLITools = append(badRec.snap.Capabilities.CLITools, p.CLIToolObservation{
		Name: p.CLIToolCodex, State: p.ObservationUnavailable, Reason: p.CLIReasonSandboxRefused,
	})
	s.runners[badID] = badRec
	s.runnersMu.Unlock()
	changed := runtimeFactFor(t, s, "demo")
	if !changed.Blocked || changed.Signature == fact.Signature {
		t.Fatalf("changed mismatch must change the signature: %+v", changed)
	}
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != 2 || rec.projects[1] != "demo" {
		t.Fatalf("material change must re-alert once: %v", rec.calls())
	}
	if rec.requests[1] == firstEpisode {
		t.Fatal("a new mismatch episode must carry a fresh request ID")
	}
	secondEpisode := rec.requests[1]

	// Recovery clears the durable episode even though the recovered fact is
	// not blocked; no alert is owed on the healthy observation.
	runtimeOnlineRunner(t, s, goodID)
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != 2 {
		t.Fatalf("recovery must not alert: %v", rec.calls())
	}
	if got := s.readRuntimeAlertState("demo"); got.Signature != "" || got.RequestID != "" {
		t.Fatalf("recovery must clear the episode, got %+v", got)
	}

	// Recurrence with the identical mismatch signature re-alerts, because
	// the recovery re-armed the project — under a fresh request ID, so the
	// provider's uuid dedup can never suppress the required fresh alert.
	runtimeOfflineRunner(t, s, goodID)
	again := runtimeFactFor(t, s, "demo")
	if again.Signature != changed.Signature {
		t.Fatalf("recurrence signature %q diverged from the last blocked state %q", again.Signature, changed.Signature)
	}
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != 3 || rec.projects[2] != "demo" {
		t.Fatalf("recurrence after recovery must re-alert: %v", rec.calls())
	}
	if rec.requests[2] == secondEpisode || rec.requests[2] == firstEpisode {
		t.Fatalf("recurrence must alert under a fresh request ID: %v", rec.requests)
	}
	// And an unchanged recurrence stays deduped across repeated rounds.
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != 3 {
		t.Fatalf("armed recurrence must not re-alert: %v", rec.calls())
	}
}

// TestRuntimeCapabilityAlertNoChannel1085: without a registered channel the
// round neither sends nor arms, so a channel registering later still sees
// the first alert of the ongoing mismatch.
func TestRuntimeCapabilityAlertNoChannel1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	fact := runtimeAlertBlockedEnv(t, s, goodID, badID)

	s.runtimeAlertRound(context.Background())
	if got := s.readRuntimeAlertState("demo"); got.Signature != "" || got.RequestID != "" {
		t.Fatalf("no-channel round must not journal an episode, got %+v", got)
	}

	rec := &runtimeAlertRecorder{}
	rec.register(s)
	s.runtimeAlertRound(context.Background())
	if len(rec.projects) != 1 || rec.projects[0] != "demo" || rec.requests[0] == "" {
		t.Fatalf("late channel must receive the ongoing mismatch's alert: %v", rec.calls())
	}
	if got := s.readRuntimeAlertState("demo"); got.Signature != fact.Signature || got.RequestID != rec.requests[0] {
		t.Fatalf("late channel's episode = %+v", got)
	}
}

// TestRuntimeCapabilityAlertRouting1085: a channel only ever receives the
// projects it declared it serves — an unrelated project is never routed to
// it, so no channel logs a permanent failure for a project it cannot
// deliver.
func TestRuntimeCapabilityAlertRouting1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	runtimeAlertBlockedEnv(t, s, goodID, badID)

	feishu := &runtimeAlertRecorder{serves: func(project string) bool { return project == "demo" }}
	feishu.register(s)
	other := &runtimeAlertRecorder{serves: func(project string) bool { return project == "other-project" }}
	other.register(s)
	s.runtimeAlertRound(context.Background())
	if len(feishu.projects) != 1 || feishu.projects[0] != "demo" {
		t.Fatalf("serving channel must receive the alert: %v", feishu.calls())
	}
	if len(other.projects) != 0 {
		t.Fatalf("a channel must never receive a project it does not serve: %v", other.calls())
	}
}

// TestRuntimeCapabilityAlertFiniteRetry1085: a definite non-send retries on
// the next bounded round under the same per-episode request ID, up to the
// finite attempt bound, after which the episode stops retrying.
func TestRuntimeCapabilityAlertFiniteRetry1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	runtimeAlertBlockedEnv(t, s, goodID, badID)

	rec := &runtimeAlertRecorder{}
	rec.status = func(ctx context.Context) p.NoticeReceiptStatus { return p.ReceiptNotSent }
	rec.register(s)
	ctx := context.Background()
	for i := 0; i < runtimeAlertMaxAttempts; i++ {
		s.runtimeAlertRound(ctx)
	}
	if len(rec.projects) != runtimeAlertMaxAttempts {
		t.Fatalf("a definite non-send must retry every bounded round up to the finite bound: %d sends", len(rec.projects))
	}
	for _, id := range rec.requests {
		if id != rec.requests[0] {
			t.Fatalf("one episode must keep one stable request ID across retries: %v", rec.requests)
		}
	}
	if got := s.readRuntimeAlertState("demo"); got.Unresolved || got.ArmedAt != "" {
		t.Fatalf("exhausted episode state = %+v, want unarmed and resolved-not-unknown", got)
	}
	// Past the finite bound: no further sends while the mismatch persists.
	s.runtimeAlertRound(ctx)
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != runtimeAlertMaxAttempts {
		t.Fatalf("an exhausted episode must stop retrying: %v", rec.calls())
	}
	// A new mismatch episode re-opens the alerting with a fresh request ID.
	s.runnersMu.Lock()
	badRec := s.runners[badID]
	badRec.snap.Capabilities.CLITools = append(badRec.snap.Capabilities.CLITools, p.CLIToolObservation{
		Name: p.CLIToolCodex, State: p.ObservationUnavailable, Reason: p.CLIReasonSandboxRefused,
	})
	s.runners[badID] = badRec
	s.runnersMu.Unlock()
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != runtimeAlertMaxAttempts+1 {
		t.Fatalf("a new episode must alert again past the old bound: %v", rec.calls())
	}
	if rec.requests[runtimeAlertMaxAttempts] == rec.requests[0] {
		t.Fatal("a new episode must carry a fresh request ID")
	}
}

// TestRuntimeCapabilityAlertUnknownStops1085: an unknown send outcome is
// never blindly retried — the episode's request ID can no longer be proven
// safe against provider-side dedup, so the round sends once and stops.
func TestRuntimeCapabilityAlertUnknownStops1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	runtimeAlertBlockedEnv(t, s, goodID, badID)

	rec := &runtimeAlertRecorder{}
	rec.status = func(ctx context.Context) p.NoticeReceiptStatus { return p.ReceiptUnknown }
	rec.register(s)
	ctx := context.Background()
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != 1 {
		t.Fatalf("the first unknown attempt must still be made: %v", rec.calls())
	}
	s.runtimeAlertRound(ctx)
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != 1 {
		t.Fatalf("an unknown outcome must stop the episode's retries: %v", rec.calls())
	}
	if got := s.readRuntimeAlertState("demo"); !got.Unresolved {
		t.Fatalf("unknown episode must be durably marked unresolved, got %+v", got)
	}
}

// TestRuntimeCapabilityAlertBoundedSend1085: the sampler's bounded ctx is
// propagated down to the channel's send — a channel whose transport hangs
// releases exactly when the per-send budget expires, with no goroutine the
// Server abandons, and the expired attempt counts against the episode.
func TestRuntimeCapabilityAlertBoundedSend1085(t *testing.T) {
	// Not parallel: this test rewrites the package-level
	// runtimeAlertSendTimeout, which parallel sibling tests read through
	// runtimeAlertRound; sequential top-level tests run before any parallel
	// test resumes, so the write cannot race with a concurrent reader.
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	runtimeAlertBlockedEnv(t, s, goodID, badID)

	old := runtimeAlertSendTimeout
	runtimeAlertSendTimeout = 50 * time.Millisecond
	t.Cleanup(func() { runtimeAlertSendTimeout = old })

	hung := make(chan struct{})
	rec := &runtimeAlertRecorder{}
	rec.status = func(ctx context.Context) p.NoticeReceiptStatus {
		select {
		case <-ctx.Done():
			close(hung)
			return p.ReceiptUnknown
		case <-time.After(5 * time.Second):
			return p.ReceiptConfirmed
		}
	}
	rec.register(s)
	start := time.Now()
	s.runtimeAlertRound(context.Background())
	if time.Since(start) > 2*time.Second {
		t.Fatal("the round must return when the per-send budget expires")
	}
	select {
	case <-hung:
	default:
		t.Fatal("the bounded ctx never reached the channel's send")
	}
	if got := s.readRuntimeAlertState("demo"); !got.Unresolved {
		t.Fatalf("an expired send is outcome-unknown and must stop the episode, got %+v", got)
	}
}

// TestRuntimeCapabilityAlertFailureIsolation1085: a failing channel keeps
// the signature unarmed (the next round retries), never panics the round,
// and a later confirmed send arms and stops the retries.
func TestRuntimeCapabilityAlertFailureIsolation1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	fact := runtimeAlertBlockedEnv(t, s, goodID, badID)

	ctx := context.Background()
	failing := &runtimeAlertRecorder{}
	failing.status = func(ctx context.Context) p.NoticeReceiptStatus { return p.ReceiptNotSent }
	failing.register(s)
	s.runtimeAlertRound(ctx)
	if len(failing.projects) != 1 {
		t.Fatalf("failing channel must still be attempted: %v", failing.calls())
	}
	if got := s.readRuntimeAlertState("demo"); got.ArmedAt != "" {
		t.Fatalf("failed send must not arm, got %+v", got)
	}
	// Retry on the next round, same episode request ID, still unarmed.
	s.runtimeAlertRound(ctx)
	if len(failing.projects) != 2 || failing.requests[1] != failing.requests[0] {
		t.Fatalf("undelivered alert must retry the same episode: %v", failing.calls())
	}

	confirmed := &runtimeAlertRecorder{}
	confirmed.register(s)
	s.runtimeAlertRound(ctx)
	if len(confirmed.projects) != 1 {
		t.Fatalf("confirmed channel must receive the alert: %v", confirmed.calls())
	}
	if got := s.readRuntimeAlertState("demo"); got.Signature != fact.Signature || got.ArmedAt == "" {
		t.Fatalf("confirmed send must arm, got %+v", got)
	}
	before := len(confirmed.projects)
	s.runtimeAlertRound(ctx)
	if len(confirmed.projects) != before {
		t.Fatal("armed mismatch must stop further sends")
	}
}

// TestRuntimeCapabilityAlertNotBlockedNoop1085: a healthy project round is
// a pure no-op — no channel call, no durable record — even with a channel
// registered.
func TestRuntimeCapabilityAlertNotBlockedNoop1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	addCapableRunner(t, s, goodID, map[string][]string{p.CLIToolCodex: {"gpt-x"}})
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "gpt-x"}); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	if runtimeFactFor(t, s, "demo").Blocked {
		t.Fatal("a capable online Runner must not block")
	}
	rec := &runtimeAlertRecorder{}
	rec.register(s)
	s.runtimeAlertRound(context.Background())
	if len(rec.projects) != 0 {
		st := s.readRuntimeAlertState("demo")
		t.Fatalf("healthy project must be a no-op: calls=%v state=%+v", rec.calls(), st)
	}
}

// TestRuntimeAlertCrashJournalResume1085: an attempt whose outcome was
// never recorded (a crash or cancelled round after the pre-send journal)
// resolves against the provider's uuid dedup window — inside it the same
// request ID resumes (the channel dedups and reconciles the provider's
// history, so the resume is provably safe), beyond it the episode stops
// instead of blindly repeating.
func TestRuntimeAlertCrashJournalResume1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	fact := runtimeAlertBlockedEnv(t, s, goodID, badID)

	rec := &runtimeAlertRecorder{}
	rec.register(s)
	ctx := context.Background()

	// Crash after the pre-send journal: the state records an in-flight
	// attempt with no outcome, moments ago.
	st := runtimeAlertState{
		Signature: fact.Signature, RequestID: "ep-crash",
		Attempts: 1, AttemptedAt: s.now().UTC().Format(time.RFC3339Nano),
	}
	if err := s.writeRuntimeAlertState("demo", st); err != nil {
		t.Fatal(err)
	}
	s.runtimeAlertRound(ctx)
	if len(rec.projects) != 1 || rec.requests[0] != "ep-crash" {
		t.Fatalf("a recent lost outcome must resume the same episode request ID: %v", rec.calls())
	}
	if got := s.readRuntimeAlertState("demo"); got.Outcome != "confirmed" || got.ArmedAt == "" {
		t.Fatalf("resumed episode must record its known outcome, got %+v", got)
	}

	// A lost outcome older than the provider's uuid dedup window can no
	// longer be proven safe to repeat: the episode stops durably instead.
	s2, _, _, _, _ := modelEnv(t)
	runtimeAlertBlockedEnv(t, s2, goodID, badID)
	rec2 := &runtimeAlertRecorder{}
	rec2.register(s2)
	stale := runtimeAlertState{
		Signature: fact.Signature, RequestID: "ep-stale",
		Attempts: 1, AttemptedAt: s2.now().UTC().Add(-2 * runtimeAlertUUIDWindow).Format(time.RFC3339Nano),
	}
	if err := s2.writeRuntimeAlertState("demo", stale); err != nil {
		t.Fatal(err)
	}
	s2.runtimeAlertRound(ctx)
	if len(rec2.projects) != 0 {
		t.Fatalf("a stale lost outcome must never be blindly repeated: %v", rec2.calls())
	}
	if got := s2.readRuntimeAlertState("demo"); !got.Unresolved {
		t.Fatalf("a stale lost outcome must durably stop the episode, got %+v", got)
	}
	s2.runtimeAlertRound(ctx)
	if len(rec2.projects) != 0 {
		t.Fatalf("the stopped episode must stay stopped: %v", rec2.calls())
	}
}

// TestRuntimeAlertCrashReplayKeepsEarliestAttempt1085: repeated interrupted
// replays of an in-flight attempt keep the earliest journaled instant. The
// last replay may be recent, but the safety proof runs against the first
// possible write — once that is outside the provider's uuid dedup window
// the episode stops instead of sliding the deadline forward with every
// replay. A future or inconsistent timestamp is unverifiable and stops the
// episode too.
func TestRuntimeAlertCrashReplayKeepsEarliestAttempt1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	clock := newClock()
	s.now = clock.Now
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	fact := runtimeAlertBlockedEnv(t, s, goodID, badID)

	rec := &runtimeAlertRecorder{}
	rec.register(s)

	// The first possible write: an in-flight attempt journaled at T0 with
	// no outcome.
	firstWrite := clock.Now()
	st := runtimeAlertState{
		Signature: fact.Signature, RequestID: "ep-replay",
		Attempts: 1, AttemptedAt: firstWrite.UTC().Format(time.RFC3339Nano),
	}
	if err := s.writeRuntimeAlertState("demo", st); err != nil {
		t.Fatal(err)
	}

	// Two interrupted replays inside the window: a cancelled context stops
	// the round right after the pre-send journal, so the outcome stays
	// empty and the episode stays in flight. The serving Runner's heartbeat
	// is refreshed so the mismatch fact — and its stable signature — stay
	// unchanged across the simulated clock steps.
	for i, step := range []time.Duration{runtimeAlertUUIDWindow / 2, runtimeAlertUUIDWindow / 2} {
		clock.Add(step)
		runtimeOnlineRunner(t, s, badID)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		s.runtimeAlertRound(ctx)
		if got := s.readRuntimeAlertState("demo"); got.Unresolved || got.Outcome != "" {
			t.Fatalf("replay %d inside the window must resume in flight, got %+v", i+1, got)
		}
		if got := s.readRuntimeAlertState("demo").AttemptedAt; got != st.AttemptedAt {
			t.Fatalf("replay %d must keep the earliest journaled instant %s, got %s", i+1, st.AttemptedAt, got)
		}
	}

	// The last replay was moments ago, but the first possible write is now
	// outside the original window: the episode stops durably, no send.
	clock.Add(runtimeAlertUUIDWindow / 5)
	runtimeOnlineRunner(t, s, badID)
	s.runtimeAlertRound(context.Background())
	if len(rec.projects) != 0 {
		t.Fatalf("replays must never send while the safety proof is unresolved: %v", rec.calls())
	}
	if got := s.readRuntimeAlertState("demo"); !got.Unresolved {
		t.Fatalf("a first write outside the original window must stop the episode, got %+v", got)
	}

	// A future journaled instant cannot anchor the dedup proof: unverifiable.
	s3, _, _, _, _ := modelEnv(t)
	runtimeAlertBlockedEnv(t, s3, goodID, badID)
	rec3 := &runtimeAlertRecorder{}
	rec3.register(s3)
	future := runtimeAlertState{
		Signature: fact.Signature, RequestID: "ep-future",
		Attempts: 1, AttemptedAt: s3.now().UTC().Add(time.Hour).Format(time.RFC3339Nano),
	}
	if err := s3.writeRuntimeAlertState("demo", future); err != nil {
		t.Fatal(err)
	}
	s3.runtimeAlertRound(context.Background())
	if len(rec3.projects) != 0 {
		t.Fatalf("a future timestamp must never be treated as provably safe: %v", rec3.calls())
	}
	if got := s3.readRuntimeAlertState("demo"); !got.Unresolved {
		t.Fatalf("a future timestamp must stop the episode as unverifiable, got %+v", got)
	}
}

// TestRuntimeAlertCancelledRoundPersistsUnknown1085: a round cancelled
// mid-send whose result is uncertain durably stops the episode even though
// the round never reached its outcome switch — a restart must not blindly
// repeat an uncertain send; a definite non-send keeps its finite retry.
func TestRuntimeAlertCancelledRoundPersistsUnknown1085(t *testing.T) {
	t.Parallel()
	s, _, _, _, _ := modelEnv(t)
	const goodID = "1111111111111111"
	const badID = "2222222222222222"
	runtimeAlertBlockedEnv(t, s, goodID, badID)

	rec := &runtimeAlertRecorder{}
	ctx, cancel := context.WithCancel(context.Background())
	rec.status = func(ctx context.Context) p.NoticeReceiptStatus {
		// The Server's round is cancelled while the send is in flight, and
		// the send still reports an uncertain outcome.
		cancel()
		return p.ReceiptUnknown
	}
	rec.register(s)
	s.runtimeAlertRound(ctx)
	cancel()
	if got := s.readRuntimeAlertState("demo"); !got.Unresolved {
		t.Fatalf("an uncertain cancelled round must durably stop the episode, got %+v", got)
	}
	if n := len(rec.projects); n != 1 {
		t.Fatalf("exactly one uncertain attempt must have been made: %v", rec.calls())
	}
	// The unknown outcome must survive as a stop across later rounds.
	s.runtimeAlertRound(context.Background())
	if len(rec.projects) != 1 {
		t.Fatalf("an uncertain cancelled round must never retry: %v", rec.calls())
	}
}
