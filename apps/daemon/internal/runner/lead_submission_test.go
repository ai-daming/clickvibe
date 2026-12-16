package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const validLeadSubmission = `{"status":"done","summary":"complete"}`

func TestLeadSubmissionSaveRejectsEmptyLogPath(t *testing.T) {
	if err := saveLeadSubmission("", validLeadSubmission); err == nil {
		t.Fatal("expected empty logPath to be rejected")
	}
}

func TestLeadSubmissionSaveAndReadRoundTrip(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")

	if err := saveLeadSubmission(logPath, validLeadSubmission); err != nil {
		t.Fatalf("saveLeadSubmission() error = %v", err)
	}

	if _, err := os.Stat(logPath + ".lead-decision.json"); err != nil {
		t.Fatalf("submission file missing: %v", err)
	}

	got, err := readLeadSubmission(logPath)
	if err != nil {
		t.Fatalf("readLeadSubmission() error = %v", err)
	}
	if got != validLeadSubmission {
		t.Fatalf("readLeadSubmission() = %q, want %q", got, validLeadSubmission)
	}
}

func TestLeadSubmissionReadMissingReturnsEmpty(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")

	got, err := readLeadSubmission(logPath)
	if err != nil {
		t.Fatalf("readLeadSubmission() error = %v", err)
	}
	if got != "" {
		t.Fatalf("readLeadSubmission() = %q, want empty", got)
	}

	got, err = readLeadSubmission("")
	if err != nil {
		t.Fatalf("readLeadSubmission(empty) error = %v", err)
	}
	if got != "" {
		t.Fatalf("readLeadSubmission(empty) = %q, want empty", got)
	}
}

func TestLeadSubmissionSaveSameDecisionIdempotent(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")

	if err := saveLeadSubmission(logPath, validLeadSubmission); err != nil {
		t.Fatalf("first saveLeadSubmission() error = %v", err)
	}
	if err := saveLeadSubmission(logPath, validLeadSubmission); err != nil {
		t.Fatalf("repeated saveLeadSubmission() error = %v", err)
	}

	got, err := readLeadSubmission(logPath)
	if err != nil {
		t.Fatalf("readLeadSubmission() error = %v", err)
	}
	if got != validLeadSubmission {
		t.Fatalf("readLeadSubmission() = %q, want %q", got, validLeadSubmission)
	}
}

func TestLeadSubmissionSaveDifferentDecisionConflicts(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")
	first := validLeadSubmission
	second := `{"status":"review","summary":"waiting"}`

	if err := saveLeadSubmission(logPath, first); err != nil {
		t.Fatalf("first saveLeadSubmission() error = %v", err)
	}
	if err := saveLeadSubmission(logPath, second); err != errLeadSubmissionConflict {
		t.Fatal("expected conflicting decision to be rejected")
	}

	got, err := readLeadSubmission(logPath)
	if err != nil {
		t.Fatalf("readLeadSubmission() error = %v", err)
	}
	if got != first {
		t.Fatalf("readLeadSubmission() = %q, want original %q", got, first)
	}
}

func TestLeadSubmissionSaveInvalidDecisionRejected(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")

	if err := saveLeadSubmission(logPath, `not-json`); err == nil {
		t.Fatal("expected invalid decision to be rejected")
	}
	if _, err := os.Stat(logPath + ".lead-decision.json"); !os.IsNotExist(err) {
		t.Fatalf("submission file should not exist after invalid decision, stat err = %v", err)
	}
}

func TestLeadSubmissionFileErrorsAreRedacted(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "missing", "turn.json")

	err := saveLeadSubmission(logPath, validLeadSubmission)
	if err == nil {
		t.Fatal("expected saveLeadSubmission() to fail for missing directory")
	}
	if strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), validLeadSubmission) {
		t.Fatalf("error leaked path or content: %v", err)
	}

	if _, err := readLeadSubmission(filepath.Join(dir, "turn.json")); err != nil {
		t.Fatalf("readLeadSubmission() on absent file error = %v", err)
	}
}

func leadSubmissionTestController(t *testing.T, logPath string, op *actorOperation) *TaskController {
	t.Helper()
	rt := &controllerActor{
		actor:     store.Actor{ID: "lead-1"},
		turn:      &store.ActorTurn{ID: 7, LogPath: logPath},
		operation: op,
	}
	return &TaskController{
		leadID: "lead-1",
		actors: map[string]*controllerActor{"lead-1": rt},
	}
}

func TestLeadSubmissionInFlightSteerRejected(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")
	c := leadSubmissionTestController(t, logPath, &actorOperation{kind: actorSteer})
	if err := c.submitLeadDecision(7, validLeadSubmission); err != errLeadSubmissionRejected {
		t.Fatalf("submitLeadDecision() error = %v, want %v", err, errLeadSubmissionRejected)
	}
	if c.actors["lead-1"].deferSteer {
		t.Fatal("rejected in-flight decision must not defer steer")
	}
	if _, err := os.Stat(logPath + ".lead-decision.json"); !os.IsNotExist(err) {
		t.Fatalf("rejected in-flight decision must not write a file, stat err = %v", err)
	}
}

func TestLeadSubmissionSaveFailureLeavesDeferSteerUnset(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "missing", "turn.json")
	c := leadSubmissionTestController(t, logPath, nil)
	err := c.submitLeadDecision(7, validLeadSubmission)
	if err != errLeadSubmissionFile {
		t.Fatalf("submitLeadDecision() error = %v, want %v", err, errLeadSubmissionFile)
	}
	if c.actors["lead-1"].deferSteer {
		t.Fatal("failed decision save must not defer steer")
	}
}

func TestLeadSubmissionSuccessAndIdempotentSetDeferSteer(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "turn.json")
	c := leadSubmissionTestController(t, logPath, nil)
	if err := c.submitLeadDecision(7, validLeadSubmission); err != nil {
		t.Fatalf("submitLeadDecision() error = %v", err)
	}
	if !c.actors["lead-1"].deferSteer {
		t.Fatal("successful decision save must defer steer")
	}
	c.actors["lead-1"].deferSteer = false
	if err := c.submitLeadDecision(7, validLeadSubmission); err != nil {
		t.Fatalf("idempotent submitLeadDecision() error = %v", err)
	}
	if !c.actors["lead-1"].deferSteer {
		t.Fatal("idempotent decision save must defer steer")
	}
}

func TestLeadSubmissionAdoptedRunningTakeoverReadsDecision(t *testing.T) {
	h := newLeadResetHarness(t, designResetReport, 0)
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(700000, 500000))
	running := h.startSeededTurn(t, "lead-old-session", "adopted round")
	if err := saveLeadSubmission(running.LogPath, doneVerdict()); err != nil {
		t.Fatalf("saveLeadSubmission() error = %v", err)
	}

	attached := make(chan attachedAttach, 1)
	live := newMockDetached()
	h.detached = &DetachedSessions{Attach: func(_ context.Context, cfg SessionConfig, _ shim.Meta, anchor string) (DetachableSession, error) {
		attached <- attachedAttach{cfg: cfg, anchor: anchor}
		return live, nil
	}}
	h.adopted = map[string]shim.Meta{store.LeadActorID(h.task.ID): {TaskID: h.task.ID, ActorID: store.LeadActorID(h.task.ID), Role: "lead"}}
	h.start(t)

	nextValue(t, h.ctx, attached)
	if rt := h.c.actors[h.c.leadID]; rt == nil || !rt.deferSteer {
		t.Fatalf("takeover with accepted decision must defer steer: %+v", rt)
	}
	live.mu.Lock()
	live.events <- SessionEvent{Kind: SessionTurnFinished, leadSubmission: doneVerdict(), Usage: Usage{In: 5, Out: 1}}
	live.mu.Unlock()
	out := nextValue(t, h.ctx, h.exit)
	if out.err != nil || out.outcome.Verdict.Status != "done" {
		t.Fatalf("controller exit after takeover: %+v err=%v", out, out.err)
	}
}

func TestLeadSubmissionAdoptedRunningTakeoverReadFailure(t *testing.T) {
	h := newLeadResetHarness(t, designResetReport, 0)
	h.seedPriorLeadRound(t, "lead-old-session", codexUsageLine(700000, 500000))
	running := h.startSeededTurn(t, "lead-old-session", "adopted round")
	if err := os.Mkdir(leadSubmissionPath(running.LogPath), 0o700); err != nil {
		t.Fatal(err)
	}

	called := false
	h.detached = &DetachedSessions{Attach: func(_ context.Context, _ SessionConfig, _ shim.Meta, _ string) (DetachableSession, error) {
		called = true
		return newMockDetached(), nil
	}}
	h.adopted = map[string]shim.Meta{store.LeadActorID(h.task.ID): {TaskID: h.task.ID, ActorID: store.LeadActorID(h.task.ID), Role: "lead"}}
	h.start(t)

	out := nextValue(t, h.ctx, h.exit)
	if out.err == nil || !strings.Contains(out.err.Error(), errLeadSubmissionFile.Error()) {
		t.Fatalf("takeover read failure was not surfaced: %+v", out)
	}
	if called {
		t.Fatal("takeover must not attach after a decision read failure")
	}
}
