package server

// #1086 wave 3 follow-up: the final admission gate validates the prepared
// candidate's frozen identity snapshot against the exact current
// per-requester configured fold. These tests drive the real
// withIdentitySnapshot freeze, real admin config writes and the real
// heartbeat registry in a deterministic interleave: model A is frozen onto
// a prepared snapshot, then the configured model changes to B and the
// latest heartbeat supports only B — the capability fact alone would permit
// the dispatch, but the stale candidate must be dropped (no failure, no
// wait, no lease), so a fresh claim can rebuild the snapshot. The no-model
// → configured transition, the unchanged-config match and the queue's
// no-snapshot exception are pinned alongside.

import (
	"context"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// finalGateCtx identifies the requesting Runner the way the authenticated
// claim route does.
func finalGateCtx(id string) context.Context {
	return context.WithValue(context.Background(), claimRunnerKey{}, runnerIdentity{id: id})
}

func TestFinalClaimGateStaleSnapshotFold1086(t *testing.T) {
	codex := func(m string) *p.IdentityModel { return &p.IdentityModel{CLI: p.CLIToolCodex, Model: m} }

	// Model A is configured and frozen onto the prepared snapshot; then the
	// configured model moves to B and the latest heartbeat supports only B.
	s, h, _, pr, _ := gateEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolCodex: {"gpt-a"}})
	if _, err := s.SetProjectDefaultModel("demo", codex("gpt-a")); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	ctx := finalGateCtx(gateRunnerGood)
	job, err := s.withIdentitySnapshot(ctx, p.Job{Project: pr}, "demo")
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if got := gateSnapshotModel(job, "worker"); got == nil || got.Model != "gpt-a" {
		t.Fatalf("prepared snapshot worker model %+v, want gpt-a", got)
	}
	// The configured model moves to B with a valid heartbeat behind it: the
	// latest heartbeat supports only B, so the capability fact permits the
	// runner — exactly the race window.
	modelBeat(t, h, gateRunnerGood, gateCapsCodexModels("gpt-b"))
	if _, err := s.SetProjectDefaultModel("demo", codex("gpt-b")); err != nil {
		t.Fatalf("set project default: %v", err)
	}

	fact, stale, err := s.finalClaimGate(ctx, "demo", &job)
	if err != nil {
		t.Fatalf("final gate: %v", err)
	}
	if !stale {
		t.Fatal("stale snapshot (frozen gpt-a, configured gpt-b) must drop the candidate")
	}
	// The race in one line: the capability fact itself permits this Runner,
	// because the heartbeat satisfies the new configuration — only the
	// snapshot comparison closes the hole.
	if !fact.AllowsRunner(gateRunnerGood) {
		t.Fatalf("expected the capability fact alone to permit the runner: %+v", fact)
	}
	gateDecisionNoWait(t, pr, "t1")

	// A fresh freeze against the current configuration matches again.
	fresh, err := s.withIdentitySnapshot(ctx, p.Job{Project: pr}, "demo")
	if err != nil {
		t.Fatalf("re-freeze: %v", err)
	}
	if _, stale, err := s.finalClaimGate(ctx, "demo", &fresh); err != nil || stale {
		t.Fatalf("fresh snapshot must match the current fold: stale=%v err=%v", stale, err)
	}
}

// TestFinalClaimGateNoModelToConfigured1086 covers the transition in the
// other direction: a snapshot frozen under no requirement at all (every
// member model unset) goes stale the moment a model requirement is
// configured — the prepared no-model job must not be admitted against a
// fold it never carried.
func TestFinalClaimGateNoModelToConfigured1086(t *testing.T) {
	codex := func(m string) *p.IdentityModel { return &p.IdentityModel{CLI: p.CLIToolCodex, Model: m} }
	s, _, _, pr, _ := gateEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolCodex: {"gpt-a"}})
	ctx := finalGateCtx(gateRunnerGood)
	job, err := s.withIdentitySnapshot(ctx, p.Job{Project: pr}, "demo")
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if got := gateSnapshotModel(job, "worker"); got != nil {
		t.Fatalf("no-model freeze must leave member models unset, got %+v", got)
	}
	if _, err := s.SetProjectDefaultModel("demo", codex("gpt-a")); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	gateSetRunnerCaps(t, s, gateRunnerGood, gateCapsCodexModels("gpt-a"))
	if _, stale, err := s.finalClaimGate(ctx, "demo", &job); err != nil || !stale {
		t.Fatalf("no-model snapshot under a newly configured requirement must drop: stale=%v err=%v", stale, err)
	}
	gateDecisionNoWait(t, pr, "t1")
}

// TestFinalClaimGateExceptions1086 pins the two exceptions: the queue's
// mechanical re-verification carries no snapshot and is never stale, and an
// unchanged configuration keeps a matching snapshot valid even while a
// requirement is active.
func TestFinalClaimGateExceptions1086(t *testing.T) {
	codex := func(m string) *p.IdentityModel { return &p.IdentityModel{CLI: p.CLIToolCodex, Model: m} }
	s, _, _, _, _ := gateEnv(t)
	addCapableRunner(t, s, gateRunnerGood, map[string][]string{p.CLIToolCodex: {"gpt-a"}})
	if _, err := s.SetProjectDefaultModel("demo", codex("gpt-a")); err != nil {
		t.Fatalf("set project default: %v", err)
	}
	ctx := finalGateCtx(gateRunnerGood)

	// Queue exception: no snapshot, never stale — the capability side of
	// the gate still applies unchanged.
	queueJob := p.Job{Queue: &p.QueueVerify{}}
	fact, stale, err := s.finalClaimGate(ctx, "demo", &queueJob)
	if err != nil || stale {
		t.Fatalf("no-snapshot queue job must not be stale: stale=%v err=%v", stale, err)
	}
	if !fact.AllowsRunner(gateRunnerGood) {
		t.Fatalf("capability side must still judge the queue requester: %+v", fact)
	}

	// Unchanged configuration: the matching snapshot stays valid.
	job, err := s.withIdentitySnapshot(ctx, p.Job{}, "demo")
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if _, stale, err := s.finalClaimGate(ctx, "demo", &job); err != nil || stale {
		t.Fatalf("unchanged config must keep the snapshot valid: stale=%v err=%v", stale, err)
	}
}
