package runner

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestDesignResetThroughReviewDriftAndHumanReply(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.repo.MaxReviewRounds = 6
	f.repo.MaxConsecutiveDesignTrips = 2
	f.driftOnLead = func(call int) bool { return call == 3 }

	agent := f.engine.Agent
	f.engine.Agent = fakeRole(func(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
		result, err := agent.Run(ctx, req, hooks)
		if err != nil || req.Role.Backend != f.repo.Roles.Reviewer.Backend {
			return result, err
		}
		verdict, err := review.Parse(result.Text)
		if err != nil {
			return result, err
		}
		switch f.reviews {
		case 1:
			verdict.Decision = review.ChangesRequired
			verdict.Findings = []string{"Exercise the public output paths"}
		case 2, 3, 4:
			verdict.Decision = review.ChangesRequired
			verdict.BreakerState = "DESIGN_TRIPPED"
			verdict.ScopeAudit = "INCOMPLETE"
			verdict.DecisionBrief = "Decide where public output is sanitized"
			verdict.Findings = []string{"The pause notification bypasses the shared sanitizer"}
		default:
			verdict.BreakerState = "RELEASED"
			verdict.Findings = []string{}
		}
		data, err := json.Marshal(verdict)
		result.Text = string(data)
		return result, err
	})

	paused := f.dispatch()
	if paused.State != store.NeedsInput || paused.ResumeState != store.Running ||
		paused.ConsecutiveDesignTrips != 2 || paused.ReviewRounds != 3 || paused.BaseDriftRounds != 1 {
		t.Fatalf("wrong pause after two trips separated by baseline drift: %+v", paused)
	}
	if len(f.prompts) != 4 ||
		strings.Contains(f.prompts[1], "Design Reset") ||
		!strings.Contains(f.prompts[2], "Design Reset") ||
		!strings.Contains(f.prompts[3], "base_branch_stale") {
		t.Fatalf("expected ordinary rework, Design Reset, then baseline synchronization; got %d Lead turns", len(f.prompts))
	}
	// Only the ordinary rework turn should get the ordinary scope guidance.
	const ordinaryScope = "Keep isolated defects local."
	if strings.Contains(f.prompts[0], ordinaryScope) ||
		!strings.Contains(f.prompts[1], ordinaryScope) ||
		!strings.Contains(f.prompts[1], "representative affected paths") ||
		strings.Contains(f.prompts[2], ordinaryScope) {
		t.Fatal("ordinary rework guidance must reach the ordinary rework turn")
	}
	// The Done Gate reentry after lead_done is seeded: the turn carries both
	// the persisted Design Reset brief and the drift message in one prompt.
	if !strings.Contains(f.prompts[3], designResetBrief) {
		t.Fatalf("the baseline sync turn lost the seeded Design Reset brief: %.400q", f.prompts[3])
	}
	attention, err := f.db.OpenAttention(f.ctx, paused.ID)
	if err != nil || !strings.Contains(attention.Prompt, "Decide where public output is sanitized") {
		t.Fatalf("pause is missing the architectural decision: %+v, %v", attention, err)
	}

	const reply = "Apply the same sanitizer at each public output boundary"
	resumed := f.hitl("reply", reply)
	if resumed.State != store.Queued || resumed.ResumeState != store.Running ||
		resumed.ConsecutiveDesignTrips != paused.ConsecutiveDesignTrips || resumed.ReviewReport != paused.ReviewReport ||
		resumed.ReviewRounds != paused.ReviewRounds {
		t.Fatalf("dialogue changed the review evidence: %+v", resumed)
	}

	final := f.dispatch()
	if final.State != store.ReadyToMerge || final.ConsecutiveDesignTrips != 0 || final.ReviewRounds != 5 {
		t.Fatalf("new trip should allow rework, then RELEASED should return to the approval path: %+v", final)
	}
	if len(f.prompts) != 6 ||
		!strings.Contains(f.prompts[4], "Design Reset") ||
		!strings.Contains(f.prompts[4], reply) ||
		!strings.Contains(f.prompts[5], "Design Reset") {
		t.Fatalf("expected Design Reset seeds to carry the preserved report and the human direction; got %d Lead turns", len(f.prompts))
	}
	// Explicit session expectations (#248), not merely production-mirroring
	// fixture logic: only the ordinary rework after the non-design verdict
	// resumes the minted identity. Every boundary that seeds with the
	// persisted Design Reset report starts a fresh backend session: the
	// Design Reset rework, the Done Gate reentry (its seed still carries the
	// reset brief next to the drift event), the human reply that resumes the
	// parked phase with the report preserved, and the following rework.
	resumes := make([]bool, len(f.leadLaunches))
	for i, launch := range f.leadLaunches {
		resumes[i] = launch.resume
	}
	wantResumes := []bool{false, true, false, false, false, false}
	if !slices.Equal(resumes, wantResumes) {
		t.Fatalf("Lead session launches = %v, want %v (false=fresh start, true=resume)", resumes, wantResumes)
	}
	if !f.leadLaunches[1].resume || f.leadLaunches[1].session == "" {
		t.Fatalf("the ordinary rework did not resume a persisted identity: %+v", f.leadLaunches[1])
	}
	// The durable run rows confirm the identity hand-off: the ordinary pair
	// shares one backend session, and every Design Reset boundary persists a
	// new distinct identity minted by the fake backend driver.
	runs, err := f.db.Runs(f.ctx, final.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	sessions := make([]string, 0, len(runs))
	for _, run := range runs {
		if run.Role == "lead" && run.Label != "worktree setup" {
			sessions = append(sessions, run.SessionID)
		}
	}
	if len(sessions) != 6 || sessions[0] == "" || sessions[0] != sessions[1] ||
		sessions[2] == sessions[1] || sessions[3] == sessions[2] ||
		sessions[4] == sessions[3] || sessions[5] == sessions[4] {
		t.Fatalf("lead run sessions = %v, want 6 entries: one identity shared by the ordinary pair, then a distinct identity per Design Reset boundary", sessions)
	}
}
