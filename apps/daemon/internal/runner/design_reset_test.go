package runner

import (
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const designResetBaseline = "c0ffee0c0ffee0c0ffee0c0ffee0c0ffee0c0ffee0"

// designResetReport trips the architecture breaker: CHANGES_REQUIRED + DESIGN_TRIPPED.
const designResetReport = `{"decision":"CHANGES_REQUIRED","baseline":"` + designResetBaseline + `","breakerState":"DESIGN_TRIPPED","scopeAudit":"INCOMPLETE","summary":"Shared read path leaks raw values.","decisionBrief":"Centralize redaction enforcement.","findings":["raw phone numbers leak"]}`

const fencedDesignResetReport = "```json\n" + designResetReport + "\n```"

const normalReviewReport = `{"decision":"CHANGES_REQUIRED","baseline":"` + designResetBaseline + `","breakerState":"NORMAL","scopeAudit":"INCOMPLETE","summary":"Missing branch.","findings":["add it"]}`

const evidenceReviewReport = `{"decision":"CHANGES_REQUIRED","baseline":"` + designResetBaseline + `","breakerState":"EVIDENCE_TRIPPED","scopeAudit":"INCOMPLETE","summary":"Evidence not reproducible.","findings":["provide logs"]}`

const releasedReviewReport = `{"decision":"APPROVE","baseline":"` + designResetBaseline + `","breakerState":"RELEASED","scopeAudit":"COMPLETE","summary":"Verified."}`

// A WAIT decision never enters design mode, even with a tripped breaker.
const waitReviewReport = `{"decision":"WAIT","baseline":"` + designResetBaseline + `","breakerState":"DESIGN_TRIPPED","scopeAudit":"INCOMPLETE","summary":"Runner unavailable."}`

func TestLeadPromptDesignReset(t *testing.T) {
	repo := config.Repo{Repo: "ai-daming/clickvibe", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 241, Title: "Design reset", State: "open"}
	design := leadPrompt(repo, issue, "base-sha", nil, "", designResetReport)
	for _, want := range []string{"DESIGN_TRIPPED", "Design Reset", "frozen contract invariant", "one active worker"} {
		if !strings.Contains(design, want) {
			t.Fatalf("design reset prompt missing %q", want)
		}
	}
	if strings.Contains(design, "Before dispatching, identify what can make useful progress now") ||
		strings.Contains(design, "Address actionable findings") {
		t.Fatalf("design reset prompt kept contradictory instructions")
	}
	if fenced := leadPrompt(repo, issue, "base-sha", nil, "", fencedDesignResetReport); !strings.Contains(fenced, "one active worker") {
		t.Fatalf("fenced DESIGN_TRIPPED report did not activate design reset")
	}
}

func TestLeadPromptOrdinaryFallback(t *testing.T) {
	repo := config.Repo{Repo: "ai-daming/clickvibe", BaseBranch: "main"}
	issue := discovery.Issue{Repo: repo.Repo, Number: 241, Title: "Design reset", State: "open"}
	for name, report := range map[string]string{
		"blank": "", "normal": normalReviewReport, "evidence": evidenceReviewReport,
		"released": releasedReviewReport, "wait": waitReviewReport, "malformed": "prose only, no verdict",
	} {
		prompt := leadPrompt(repo, issue, "base-sha", nil, "", report)
		if !strings.Contains(prompt, "Before dispatching, identify what can make useful progress now") ||
			strings.Contains(prompt, "Design Reset") || strings.Contains(prompt, "one active worker") {
			t.Fatalf("%s rework prompt fell back incorrectly", name)
		}
		if report != "" && !strings.Contains(prompt, "Address actionable findings") {
			t.Fatalf("%s rework prompt lost the actionable findings instruction", name)
		}
	}
}

func designResetCapErr(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "DESIGN_TRIPPED") || !strings.Contains(err.Error(), "limit 1") {
		t.Fatalf("%s: expected design reset cap, got %v", what, err)
	}
}

func drainWorker(t *testing.T, h *controllerHarness) {
	t.Helper()
	nextValue(t, h.ctx, nextValue(t, h.ctx, h.worker).initial)
}

func TestTaskControllerDesignResetCapsOneActiveWorker(t *testing.T) {
	h := newControllerHarnessWithReview(t, 0, designResetReport, 5)
	lead := nextValue(t, h.ctx, h.lead)
	if initial := nextValue(t, h.ctx, lead.initial); !strings.Contains(initial, "one active worker") {
		t.Fatalf("seeded lead prompt missed design reset: %s", initial)
	}

	wA, dA := h.startWorker(t, "reset-core", "a/core.go")
	_, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "reset-adjacent", Prompt: "adjacent"})
	designResetCapErr(t, err, "second worker")
	_, err = h.c.Spawn(h.ctx, WorkerSpec{Label: "reset-core-retry", Prompt: "retry core reset"})
	designResetCapErr(t, err, "retry while first worker is active")

	// A finished worker frees the single slot; the next spawn works.
	dA.finish(t, "core reset committed")
	h.awaitActor(t, wA.WorkerID, store.ActorIdle)
	wB, _ := h.startWorker(t, "reset-adjacent", "b/adjacent.go")

	// Restarting the idle first worker while the second runs hits the cap.
	_, err = h.c.Send(h.ctx, wA.WorkerID, "restart", false)
	designResetCapErr(t, err, "send to idle worker")

	// Closing the active second worker frees the slot again.
	if status, err := h.c.Close(h.ctx, wB.WorkerID); err != nil || status.State != store.ActorClosed {
		t.Fatalf("close active worker: %+v %v", status, err)
	}
	if _, err := h.c.Spawn(h.ctx, WorkerSpec{Label: "reset-docs", Prompt: "docs"}); err != nil {
		t.Fatalf("spawn after closing the active worker: %v", err)
	}
	drainWorker(t, h)

	h.apply(t, "cancel", "")
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel: %+v", exit)
	}
}

func TestTaskControllerOrdinaryKeepsParallel(t *testing.T) {
	h := newControllerHarnessWithReview(t, 0, "", 2)
	lead := nextValue(t, h.ctx, h.lead)
	if initial := nextValue(t, h.ctx, lead.initial); !ordinaryFixturePrompt(initial) || strings.Contains(initial, "one active worker") {
		t.Fatalf("ordinary seed prompt changed: %s", initial)
	}
	wA, dA := h.startWorker(t, "first", "a.txt")
	wB, dB := h.startWorker(t, "second", "a.txt")
	third := WorkerSpec{Label: "third", Prompt: "implement third"}
	if _, err := h.c.Spawn(h.ctx, third); err == nil || !strings.Contains(err.Error(), "worker concurrency limit reached (2/2)") {
		t.Fatalf("third Worker must wait for capacity, got %v", err)
	}
	dA.finish(t, "done")
	h.awaitActor(t, wA.WorkerID, store.ActorIdle)
	if _, err := h.c.Spawn(h.ctx, third); err != nil {
		t.Fatalf("slot not released after first Worker finished: %v", err)
	}
	drainWorker(t, h)
	dB.finish(t, "done")
	h.awaitActor(t, wB.WorkerID, store.ActorIdle)
	h.apply(t, "cancel", "")
	if exit := nextValue(t, h.ctx, h.exit); exit.err != nil || !exit.outcome.Cancelled {
		t.Fatalf("cancel: %+v", exit)
	}
}
