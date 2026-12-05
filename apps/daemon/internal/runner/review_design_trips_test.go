package runner

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// structuredFindingStep is one scripted structuredFindings entry.
type structuredFindingStep struct {
	severity string
	summary  string
	blocking bool
}

// reviewVerdictStep is one scripted reviewer verdict.
type reviewVerdictStep struct {
	decision      string
	breakerState  string
	summary       string
	decisionBrief string
	findings      []string
	structured    []structuredFindingStep
}

// scriptedReviewer replaces only the fixture's reviewer role; Lead turns and
// everything else keep flowing through the original fixture agent.
type scriptedReviewer struct {
	f       *strictFixture
	steps   []reviewVerdictStep
	stepIdx int // index into the current steps script; reset by setSteps
	streaks []int
	// lastRaw keeps the exact verdict JSON of the latest reviewer call so
	// tests can pin the unsanitized persisted ReviewReport against it.
	lastRaw string
}

// playVerdicts wraps the fixture Agent with the scripted reviewer. The last
// step repeats once the script is exhausted, mirroring an indefinitely
// persistent reviewer stance.
func (f *strictFixture) playVerdicts(t *testing.T, steps []reviewVerdictStep) *scriptedReviewer {
	t.Helper()
	base := f.engine.Agent
	s := &scriptedReviewer{f: f, steps: steps}
	f.engine.Agent = fakeRole(func(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
		if req.Role.Backend != "claude" {
			return base.Run(ctx, req, hooks)
		}
		return s.verdict(req)
	})
	return s
}

// setSteps swaps the script between dispatches (after a human reply resumes
// a parked phase) and restarts its step index.
func (s *scriptedReviewer) setSteps(steps []reviewVerdictStep) {
	s.steps = steps
	s.stepIdx = 0
}

func (s *scriptedReviewer) verdict(req AgentRequest) (Result, error) {
	f := s.f
	head := f.git(req.WorkDir, "rev-parse", "HEAD")
	task, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		return Result{}, err
	}
	s.streaks = append(s.streaks, task.ConsecutiveDesignTrips)
	step := s.steps[len(s.steps)-1]
	if s.stepIdx < len(s.steps) {
		step = s.steps[s.stepIdx]
		s.stepIdx++
	}
	findings := step.findings
	if findings == nil {
		findings = []string{}
	}
	verdict := map[string]any{
		"decision": step.decision, "baseline": head, "breakerState": step.breakerState,
		"scopeAudit": "COMPLETE", "summary": step.summary, "decisionBrief": step.decisionBrief,
		"findings": findings,
	}
	if len(step.structured) > 0 {
		structured := make([]map[string]any, 0, len(step.structured))
		for _, finding := range step.structured {
			structured = append(structured, map[string]any{"severity": finding.severity,
				"summary": finding.summary, "blocking": finding.blocking})
		}
		verdict["structuredFindings"] = structured
	}
	data, err := json.Marshal(verdict)
	if err != nil {
		return Result{}, err
	}
	s.lastRaw = string(data)
	return Result{Text: s.lastRaw}, nil
}

func openPrompt(t *testing.T, f *strictFixture, id string) string {
	t.Helper()
	attention, err := f.db.OpenAttention(f.ctx, id)
	if err != nil {
		t.Fatalf("no open attention: %v", err)
	}
	if attention.Kind != "needs_input" {
		t.Fatalf("attention kind %q, want needs_input", attention.Kind)
	}
	for _, r := range attention.Prompt {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			t.Fatalf("attention contains control rune %q: %.400q", r, attention.Prompt)
		}
	}
	return attention.Prompt
}

// TestReviewDesignTripHardLimitKeepsPrecedence covers budget interplay: when
// the existing max_review_rounds budget is exhausted on the same verdict, its
// path keeps precedence over the design-trip escalation.
func TestReviewDesignTripHardLimitKeepsPrecedence(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.repo.MaxReviewRounds = 3
	f.repo.MaxConsecutiveDesignTrips = 3
	f.playVerdicts(t, []reviewVerdictStep{
		{decision: review.ChangesRequired, breakerState: "DESIGN_TRIPPED",
			summary: "design summary one", decisionBrief: "brief one"},
		{decision: review.ChangesRequired, breakerState: "DESIGN_TRIPPED",
			summary: "design summary two", decisionBrief: "brief two"},
		{decision: review.ChangesRequired, breakerState: "DESIGN_TRIPPED",
			summary: "design summary three", decisionBrief: "brief three"},
	})
	final := f.dispatch()
	if final.State != store.NeedsInput || final.ResumeState != store.Running {
		t.Fatalf("exhausted review budget did not park needs_input: state=%s resume=%s",
			final.State, final.ResumeState)
	}
	if final.ConsecutiveDesignTrips != 3 || final.ReviewRounds != 3 {
		t.Fatalf("budget counters wrong: trips=%d rounds=%d, want 3/3",
			final.ConsecutiveDesignTrips, final.ReviewRounds)
	}
	prompt := openPrompt(t, f, final.ID)
	if !strings.Contains(prompt, "审查轮次上限") {
		t.Fatalf("hard-limit path lost precedence: %.400q", prompt)
	}
	if strings.Contains(prompt, "提前暂停") {
		t.Fatalf("design escalation fired although the review budget was exhausted first: %.400q", prompt)
	}
	// The exhausted budget shows the final verdict's DecisionBrief (#233) and
	// suppresses the plain Summary when the brief carries useful content.
	if !strings.Contains(prompt, "brief three") || strings.Contains(prompt, "design summary three") {
		t.Fatalf("hard-limit attention lost the final DecisionBrief: %.400q", prompt)
	}
}

// TestReviewDesignTripStreakResetByOtherVerdicts walks every non-design
// accepted verdict through the real entrypoint, alternating each one with a
// design trip under max_consecutive_design_trips=2 — the threshold at which
// the early escalation fires. A reset verdict arriving right after a trip
// (including an ordinary NORMAL) must clear the streak and continue the
// ordinary loop instead of being parked by the previous verdict's count:
// WAIT (parked mid-sequence, resumed by a human reply), NORMAL,
// EVIDENCE_TRIPPED, RELEASED rework, and finally APPROVE.
func TestReviewDesignTripStreakResetByOtherVerdicts(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.repo.MaxReviewRounds = 10
	f.repo.MaxConsecutiveDesignTrips = 2
	s := f.playVerdicts(t, []reviewVerdictStep{
		{decision: review.ChangesRequired, breakerState: "DESIGN_TRIPPED",
			summary: "d1", decisionBrief: "b1"},
		{decision: review.ChangesRequired, breakerState: "NORMAL",
			summary: "normal rework right after a design trip", decisionBrief: "normal fix"},
		{decision: review.ChangesRequired, breakerState: "DESIGN_TRIPPED",
			summary: "d2", decisionBrief: "b2"},
		{decision: review.Wait, breakerState: "NORMAL", summary: "waiting on the external contract"},
	})
	final := f.dispatch()
	if final.State != store.NeedsInput || final.ResumeState != store.Reviewing {
		t.Fatalf("WAIT verdict did not park for a human: state=%s resume=%s", final.State, final.ResumeState)
	}
	if final.ConsecutiveDesignTrips != 0 {
		t.Fatalf("WAIT verdict did not clear the streak: trips=%d", final.ConsecutiveDesignTrips)
	}
	if final.ReviewRounds != 3 {
		t.Fatalf("review_rounds=%d, want 3 (WAIT consumes none)", final.ReviewRounds)
	}
	f.hitl("reply", "external contract resolved")
	s.setSteps([]reviewVerdictStep{
		{decision: review.ChangesRequired, breakerState: "EVIDENCE_TRIPPED",
			summary: "evidence rework", decisionBrief: "evidence gap"},
		{decision: review.ChangesRequired, breakerState: "DESIGN_TRIPPED",
			summary: "d3", decisionBrief: "b3"},
		{decision: review.ChangesRequired, breakerState: "RELEASED",
			summary: "released rework", decisionBrief: "released after fixes"},
		{decision: review.ChangesRequired, breakerState: "DESIGN_TRIPPED",
			summary: "d4", decisionBrief: "b4"},
		{decision: review.Approve, breakerState: "NORMAL", summary: "approved"},
	})
	final = f.dispatch()
	if final.State != store.Merged {
		t.Fatalf("reset sequence did not end merged: state=%s", final.State)
	}
	if final.ConsecutiveDesignTrips != 0 {
		t.Fatalf("APPROVE did not clear the streak: trips=%d", final.ConsecutiveDesignTrips)
	}
	if final.ReviewRounds != 8 {
		t.Fatalf("review_rounds=%d, want 8 (both WAIT verdicts consume none)", final.ReviewRounds)
	}
	// Pre-verdict persistence per reviewer call: a reset verdict at the
	// escalation threshold (review 2, right after the streak hit 1) continues
	// the loop; only DESIGN_TRIPPED verdicts observe a live streak, and every
	// reset verdict (NORMAL, WAIT, EVIDENCE_TRIPPED, RELEASED, APPROVE) is
	// preceded by one cleared it.
	want := []int{0, 1, 0, 1, 0, 0, 1, 0, 1}
	if !slices.Equal(s.streaks, want) {
		t.Fatalf("pre-verdict streaks = %v, want %v", s.streaks, want)
	}
	if _, err := f.db.OpenAttention(f.ctx, final.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("merged task kept an open attention: %v", err)
	}
}

// TestReviewDesignTripZeroLimitDisablesEscalationOnly covers the zero limit:
// early escalation never fires, while design verdicts are still persisted and
// counted until the ordinary review-round budget ends the loop.
func TestReviewDesignTripZeroLimitDisablesEscalationOnly(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	f.repo.MaxReviewRounds = 3
	f.repo.MaxConsecutiveDesignTrips = 0
	f.playVerdicts(t, []reviewVerdictStep{
		{decision: review.ChangesRequired, breakerState: "DESIGN_TRIPPED",
			summary: "design zero one", decisionBrief: "brief one"},
		{decision: review.ChangesRequired, breakerState: "DESIGN_TRIPPED",
			summary: "design zero two", decisionBrief: "brief two"},
	})
	final := f.dispatch()
	if final.State != store.NeedsInput || final.ResumeState != store.Running {
		t.Fatalf("zero limit broke the ordinary rework loop: state=%s resume=%s",
			final.State, final.ResumeState)
	}
	if final.ConsecutiveDesignTrips != 3 {
		t.Fatalf("design verdicts must still count with limit 0: trips=%d", final.ConsecutiveDesignTrips)
	}
	prompt := openPrompt(t, f, final.ID)
	if !strings.Contains(prompt, "审查轮次上限") || strings.Contains(prompt, "提前暂停") {
		t.Fatalf("zero limit did not disable early escalation only: %.400q", prompt)
	}
}

func requireCleanPrompt(t *testing.T, prompt string, banned, wanted []string) {
	t.Helper()
	for _, ban := range banned {
		if strings.Contains(prompt, ban) {
			t.Fatalf("prompt leaked %q: %.400q", ban, prompt)
		}
	}
	for _, want := range wanted {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt lacks %q: %.400q", want, prompt)
		}
	}
	for _, r := range prompt {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			t.Fatalf("prompt contains control rune %q", r)
		}
	}
}

func TestDesignTripPromptSanitization(t *testing.T) {
	t.Run("suppresses-private-component-and-sanitizes-safe-finding", func(t *testing.T) {
		task := &store.Task{
			ReplyText: "please rotate token seal sk-replysecret-987654321012 now",
			Steering:  []string{"focus password hunter2-secret first"},
		}
		// One decision-brief component quoting private text is suppressed
		// whole; the separate safe finding is still shown, with its own
		// credential redacted and control characters removed.
		verdict := &review.Verdict{Decision: review.ChangesRequired, BreakerState: "DESIGN_TRIPPED",
			Summary: "fallback summary",
			DecisionBrief: "Reviewer notes: please rotate token seal sk-replysecret-987654321012 now " +
				"applies; meanwhile api_key: live-cred-abc123 must stay hidden",
			Findings: []string{"rate limit design api_key: live-cred-abc123 must be centralized\x07"}}
		prompt := designTripPrompt(2, verdict, task)
		// "token seal" belongs to the reply literal only: its absence proves
		// the whole component was suppressed instead of partially redacted.
		requireCleanPrompt(t, prompt,
			[]string{"sk-replysecret-987654321012", "hunter2-secret", "live-cred-abc123",
				"token seal", "Reviewer notes", "fallback summary", "\x07"},
			[]string{"[凭据已省略]", "rate limit design", "连续 2 轮", "DESIGN_TRIPPED", "回复"})
	})
	t.Run("overlap-fixture-leaves-no-private-fragments", func(t *testing.T) {
		// The reply and steering literals overlap each other; a brief built
		// from their concatenation matches the reply and is suppressed whole,
		// so no fragment of either private text can survive partial redaction.
		task := &store.Task{
			ReplyText: "redesign the cache layer first",
			Steering:  []string{"cache layer first, then index"},
		}
		verdict := &review.Verdict{Decision: review.ChangesRequired, BreakerState: "DESIGN_TRIPPED",
			Summary:       "safe summary stays",
			DecisionBrief: "Plan: redesign the cache layer first, then index hot paths"}
		prompt := designTripPrompt(1, verdict, task)
		requireCleanPrompt(t, prompt,
			[]string{"redesign the cache layer", "cache layer first", "then index", "Plan:"},
			[]string{"safe summary stays"})
	})
	t.Run("prefers-findings-then-summary", func(t *testing.T) {
		findings := &review.Verdict{Decision: review.ChangesRequired, BreakerState: "DESIGN_TRIPPED",
			Summary: "fallback summary", Findings: []string{"finding one", "  ", "finding two"}}
		prompt := designTripPrompt(1, findings, &store.Task{})
		requireCleanPrompt(t, prompt, []string{"fallback summary"}, []string{"finding one", "finding two"})
		summary := &review.Verdict{Decision: review.ChangesRequired, BreakerState: "DESIGN_TRIPPED",
			Summary: "fallback summary"}
		prompt = designTripPrompt(1, summary, &store.Task{})
		requireCleanPrompt(t, prompt, nil, []string{"fallback summary"})
	})
	t.Run("caps-finding-text", func(t *testing.T) {
		verdict := &review.Verdict{Decision: review.ChangesRequired, BreakerState: "DESIGN_TRIPPED",
			DecisionBrief: strings.Repeat("x", designTripSummaryLimit) + "TAIL-SENTINEL"}
		prompt := designTripPrompt(1, verdict, &store.Task{})
		requireCleanPrompt(t, prompt, []string{"TAIL-SENTINEL"}, nil)
		if len([]rune(prompt)) > designTripSummaryLimit+200 {
			t.Fatalf("prompt exceeded the concise bound: %d runes", len([]rune(prompt)))
		}
	})
}
