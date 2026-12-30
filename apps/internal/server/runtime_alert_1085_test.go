package server

// Issue #1085: the runtime capability alert wiring tests. They pin the
// alert lifecycle only — first alert, dedup across unchanged sampling,
// re-alert on a material reason change, recovery clearing plus identical
// recurrence, the no-channel skip, and failure isolation — against the
// shared wave-1 fact, driven through the real sampling round.

import (
	"context"
	"errors"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type runtimeAlertRecorder struct {
	calls []string // "project|signature" per send attempt
	texts []string
	err   error // returned by every send when non-nil
}

func (r *runtimeAlertRecorder) send(project, signature, text string) error {
	r.calls = append(r.calls, project+"|"+signature)
	r.texts = append(r.texts, text)
	return r.err
}

func (r *runtimeAlertRecorder) register(s *Server) {
	s.OnRuntimeAlert(r.send)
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
// durable re-arm across repeated rounds.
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

	if len(rec.calls) != 1 {
		t.Fatalf("first round must send exactly one alert, got %v", rec.calls)
	}
	if got := rec.calls[0]; !strings.HasPrefix(got, "demo|") || got != "demo|"+fact.Signature {
		t.Fatalf("first alert identity = %q, want demo|%q", got, fact.Signature)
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
	if got := s.readRuntimeAlertSignature("demo"); got != fact.Signature {
		t.Fatalf("armed signature = %q, want %q", got, fact.Signature)
	}

	// Same-state repeated sampling: no replay while the fact is unchanged.
	s.runtimeAlertRound(ctx)
	if len(rec.calls) != 1 {
		t.Fatalf("unchanged state must not re-alert: %v", rec.calls)
	}

	// A material reason change (the incompatible Runner now reports a
	// concluded sandbox-refused codex probe instead of no codex probe at
	// all) yields a new signature and exactly one further alert.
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
	if len(rec.calls) != 2 || rec.calls[1] != "demo|"+changed.Signature {
		t.Fatalf("material change must re-alert once: %v", rec.calls)
	}

	// Recovery clears the durable arm even though the recovered fact is not
	// blocked; no alert is owed on the healthy observation.
	runtimeOnlineRunner(t, s, goodID)
	s.runtimeAlertRound(ctx)
	if len(rec.calls) != 2 {
		t.Fatalf("recovery must not alert: %v", rec.calls)
	}
	if got := s.readRuntimeAlertSignature("demo"); got != "" {
		t.Fatalf("recovery must clear the armed signature, got %q", got)
	}

	// Recurrence with the identical mismatch signature re-alerts, because
	// the recovery re-armed the project.
	runtimeOfflineRunner(t, s, goodID)
	again := runtimeFactFor(t, s, "demo")
	if again.Signature != changed.Signature {
		t.Fatalf("recurrence signature %q diverged from the last blocked state %q", again.Signature, changed.Signature)
	}
	s.runtimeAlertRound(ctx)
	if len(rec.calls) != 3 || rec.calls[2] != "demo|"+changed.Signature {
		t.Fatalf("recurrence after recovery must re-alert: %v", rec.calls)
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
	if got := s.readRuntimeAlertSignature("demo"); got != "" {
		t.Fatalf("no-channel round must not arm, got %q", got)
	}

	rec := &runtimeAlertRecorder{}
	rec.register(s)
	s.runtimeAlertRound(context.Background())
	if len(rec.calls) != 1 || rec.calls[0] != "demo|"+fact.Signature {
		t.Fatalf("late channel must receive the ongoing mismatch's alert: %v", rec.calls)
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
	failing := &runtimeAlertRecorder{err: errors.New("feishu down")}
	failing.register(s)
	s.runtimeAlertRound(ctx)
	if len(failing.calls) != 1 {
		t.Fatalf("failing channel must still be attempted: %v", failing.calls)
	}
	if got := s.readRuntimeAlertSignature("demo"); got != "" {
		t.Fatalf("failed send must not arm, got %q", got)
	}
	// Retry on the next round, still unarmed.
	s.runtimeAlertRound(ctx)
	if len(failing.calls) != 2 {
		t.Fatalf("undelivered alert must retry on the next round: %v", failing.calls)
	}

	confirmed := &runtimeAlertRecorder{}
	confirmed.register(s)
	s.runtimeAlertRound(ctx)
	if len(confirmed.calls) != 1 {
		t.Fatalf("confirmed channel must receive the alert: %v", confirmed.calls)
	}
	if got := s.readRuntimeAlertSignature("demo"); got != fact.Signature {
		t.Fatalf("confirmed send must arm, got %q", got)
	}
	before := len(confirmed.calls)
	s.runtimeAlertRound(ctx)
	if len(confirmed.calls) != before {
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
	if len(rec.calls) != 0 || s.readRuntimeAlertSignature("demo") != "" {
		t.Fatalf("healthy project must be a no-op: calls=%v armed=%q", rec.calls, s.readRuntimeAlertSignature("demo"))
	}
}
