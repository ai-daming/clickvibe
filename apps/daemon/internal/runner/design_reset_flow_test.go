package runner

import (
	"context"
	"encoding/json"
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
	attention, err := f.db.OpenAttention(f.ctx, paused.ID)
	if err != nil || !strings.Contains(attention.Prompt, "Decide where public output is sanitized") {
		t.Fatalf("pause is missing the architectural decision: %+v, %v", attention, err)
	}

	const reply = "Apply the same sanitizer at each public output boundary"
	resumed := f.hitl("reply", reply)
	if resumed.State != store.Queued || resumed.ResumeState != store.Running ||
		resumed.ConsecutiveDesignTrips != 0 || resumed.ReviewReport != paused.ReviewReport ||
		resumed.ReviewRounds != paused.ReviewRounds {
		t.Fatalf("reply did not restart only the consecutive counter: %+v", resumed)
	}

	final := f.dispatch()
	if final.State != store.ReadyToMerge || final.ConsecutiveDesignTrips != 0 || final.ReviewRounds != 5 {
		t.Fatalf("new trip should allow rework, then RELEASED should return to the approval path: %+v", final)
	}
	if len(f.prompts) != 6 ||
		!strings.Contains(f.prompts[4], "Design Reset") ||
		!strings.Contains(f.prompts[4], reply) ||
		!strings.Contains(f.prompts[5], "Design Reset") {
		t.Fatalf("expected the same Lead to continue Design Reset with the human direction; got %d Lead turns", len(f.prompts))
	}
}
