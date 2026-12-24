package team

import (
	"context"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The job-level hard breakers: consecutive formal reviews without an
// approval, consecutive unsettled design resets and the total active-work
// budget each pause the job for a human decision with a structured stop
// summary. The counters are independent: an invite record, a consult
// conclusion or an environmental wait never advances them.

// TestHaltOnConsecutiveFailedReviews: with max_consecutive_reviews = 2, the
// second changes conclusion in a row stops the job before the next Lead
// model call. The stop is a needs_input result (the Server holds the issue
// for a human decision and the claim is released), the summary names the
// trigger, the latest blocker and the open findings, and a halt event
// lands in the execution log.
func TestHaltOnConsecutiveFailedReviews(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/halt-reviews"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"first round flawed","findings":[{"severity":"blocker","title":"the flaw","detail":"d"}]}}`,
		`{"name":"cv_changes","arguments":{"summary":"still flawed","findings":[{"severity":"blocker","title":"the flaw","detail":"d"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"unreachable"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, MaxConsecReviews: 2}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "needs_input" {
		t.Fatalf("a job at the review breaker must pause for a human decision, got %q (%s)", res.Status, res.Summary)
	}
	for _, want := range []string{"硬熔断", "连续", "上限 2", "the flaw"} {
		if !strings.Contains(res.Summary, want) {
			t.Fatalf("stop summary must contain %q, got %q", want, res.Summary)
		}
	}
	if got := modelTurns(sink, "lead"); got != 3 {
		t.Fatalf("the breaker must fire right after the second changes conclusion, before any further turn: lead turns=%d", got)
	}
	if got := modelTurns(sink, "review"); got != 2 {
		t.Fatalf("reviewer turns=%d, want 2", got)
	}
	if !sink.hasEvent("halt", "硬熔断") {
		t.Fatalf("halt event missing from the execution log: %v", sink.kinds())
	}
}

// TestHaltOnConsecutiveDesignResets: with max_consecutive_resets = 2, the
// second design-reset record without a settling approval stops the job.
// The counter is independent of the review counter: no review ran here.
func TestHaltOnConsecutiveDesignResets(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/halt-resets"
	reset := `"findings":[{"severity":"reset","title":"retry rule broken"}]`
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_reset","arguments":{"summary":"systematic rework needed",` + reset + `}}`,
		`{"name":"cv_reset","arguments":{"summary":"still systematic",` + reset + `}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unreachable"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, TimeoutSeconds: 30, MaxConsecResets: 2}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "needs_input" {
		t.Fatalf("a job at the reset breaker must pause, got %q (%s)", res.Status, res.Summary)
	}
	if !strings.Contains(res.Summary, "设计重置") || !strings.Contains(res.Summary, "retry rule broken") {
		t.Fatalf("reset stop summary must name the resets and the finding, got %q", res.Summary)
	}
	if got := modelTurns(sink, "lead"); got != 2 {
		t.Fatalf("the reset breaker must fire right after the second reset, lead turns=%d", got)
	}
}

// TestHaltOnRunBudgetExhausted: with max_run_seconds = 2, a job whose first
// stretch of active work crosses the budget stops at the next loop
// boundary instead of starting another Lead turn.
func TestHaltOnRunBudgetExhausted(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/halt-budget"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"take your time"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `sleep 3`, []string{
		`{"name":"cv_done","arguments":{"summary":"slow but done"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `exit 15`, nil)
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, MaxRunSeconds: 2}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "needs_input" {
		t.Fatalf("an exhausted budget must pause the job, got %q (%s)", res.Status, res.Summary)
	}
	if !strings.Contains(res.Summary, "时长") || !strings.Contains(res.Summary, "上限") {
		t.Fatalf("budget stop summary must state the budget, got %q", res.Summary)
	}
	if got := modelTurns(sink, "lead"); got != 1 {
		t.Fatalf("the budget must stop the job before the next Lead turn, lead turns=%d", got)
	}
}

// TestRunBudgetPausesWhileWaitingForHuman: the budget measures active work.
// The time a job legitimately waits for a human answer does not count, so
// an overnight needs_input wait cannot burn the budget.
func TestRunBudgetPausesWhileWaitingForHuman(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000000, 0)
	var b timeBudget
	b.start = now
	if got := b.used(now.Add(time.Hour)); got != time.Hour {
		t.Fatalf("active time before any pause: %v", got)
	}
	b.pause(now.Add(time.Hour))
	if got := b.used(now.Add(9 * time.Hour)); got != time.Hour {
		t.Fatalf("paused time must not accrue: %v", got)
	}
	b.resume(now.Add(9 * time.Hour))
	if got := b.used(now.Add(10 * time.Hour)); got != 2*time.Hour {
		t.Fatalf("active time must resume after the answer: %v", got)
	}
	b.pause(now.Add(10 * time.Hour))
	if got := b.used(now.Add(11 * time.Hour)); got != 2*time.Hour {
		t.Fatalf("a second pause must hold the accrued value: %v", got)
	}
}

// TestConsecutiveCountersIndependence: the review and reset counters are
// independent, invitations and consult opinions never advance them, and
// only a settling formal approval resets them.
func TestConsecutiveCountersIndependence(t *testing.T) {
	t.Parallel()
	reset := func(id string) p.Review {
		return p.Review{Decision: p.DecisionReset, Findings: []p.Finding{{ID: id, Severity: p.SeverityReset, Title: "x"}}}
	}
	settles := func(ids ...string) p.Review {
		var fs []p.Finding
		for _, id := range ids {
			fs = append(fs, p.Finding{ID: id, Severity: p.SeverityReset, Status: p.StatusResolved, Basis: "re-verified"})
		}
		return p.Review{Decision: "approve", Findings: fs}
	}
	rounds := []p.Review{
		{Round: 1, Decision: "changes"},
		{Round: 2, Decision: p.DecisionInvite},
		{Round: 3, Decision: "wait", Kind: p.KindConsult},
		func() p.Review { r := reset("F1"); r.Round = 4; return r }(),
		{Round: 5, Decision: "changes"},
		// Restating the same reset's progress is not a new reset.
		func() p.Review { r := reset("F1"); r.Round = 6; return r }(),
	}
	if got := consecNoApprove(rounds); got != 2 {
		t.Fatalf("consecutive non-approving formal reviews = %d, want 2 (invite and consult excluded)", got)
	}
	if got := consecResets(rounds); got != 1 {
		t.Fatalf("consecutive distinct resets = %d, want 1 (a progress restatement is the same reset)", got)
	}
	rounds = append(rounds, func() p.Review { r := reset("F2"); r.Round = 7; return r }())
	if got := consecResets(rounds); got != 2 {
		t.Fatalf("a new tracked finding opens a second reset: %d", got)
	}
	rounds = append(rounds, p.Review{Round: 8, Decision: "approve", Kind: p.KindConsult})
	if got := consecNoApprove(rounds); got != 2 {
		t.Fatalf("a consult approval must not reset the formal streak: %d", got)
	}
	if got := consecResets(rounds); got != 2 {
		t.Fatalf("a consult approval must not settle a reset streak: %d", got)
	}
	// A formal approval without the settling shape leaves the reset streak
	// standing: it named no reset fate.
	rounds = append(rounds, p.Review{Round: 9, Decision: "approve"})
	if got := consecNoApprove(rounds); got != 0 {
		t.Fatalf("a formal approval resets the review streak: %d", got)
	}
	if got := consecResets(rounds); got != 2 {
		t.Fatalf("an approval that answers no reset must not truncate the streak: %d", got)
	}
	// A settling approval — one that states every standing reset's fate —
	// truncates the reset streak.
	rounds = append(rounds, func() p.Review { r := settles("F1", "F2"); r.Round = 10; return r }())
	if got := consecResets(rounds); got != 0 {
		t.Fatalf("a settling formal approval truncates the reset streak: %d", got)
	}
}

// TestInviteBatchCountsOncePerRound: the reviewers of one invitation judged
// the same snapshot together — two rejections in one batch are one rejected
// round, and a co-member's approval cannot offset a rejection. A consult
// conclusion inside the batch never changes the verdict.
func TestInviteBatchCountsOncePerRound(t *testing.T) {
	t.Parallel()
	invite := p.Review{Round: 1, Decision: p.DecisionInvite, Assignments: []p.ReviewAssignment{
		{Member: "r1"}, {Member: "r2"}, {Member: "c1", Kind: p.KindConsult},
	}}
	ans := func(member, decision, kind string, round int) p.Review {
		r := p.Review{Round: round, Decision: decision, Invite: 1, Member: member}
		r.Kind = kind
		return r
	}
	// One invite, two formal rejections, one consult wait: one rejected round.
	rounds := []p.Review{invite,
		ans("r1", "changes", "", 2), ans("r2", "changes", "", 3), ans("c1", "wait", p.KindConsult, 4)}
	if got := consecNoApprove(rounds); got != 1 {
		t.Fatalf("two rejections in one batch are one rejected round, got %d", got)
	}
	// A formal approval cannot offset the co-member's rejection.
	rounds[1] = ans("r1", "approve", "", 2)
	if got := consecNoApprove(rounds); got != 1 {
		t.Fatalf("an approval must not offset the batch's rejection, got %d", got)
	}
	// A consult-only batch gates nothing.
	consultOnly := []p.Review{
		{Round: 1, Decision: p.DecisionInvite, Assignments: []p.ReviewAssignment{{Member: "c1", Kind: p.KindConsult}}},
		ans("c1", "changes", p.KindConsult, 2),
	}
	if got := consecNoApprove(consultOnly); got != 0 {
		t.Fatalf("a consult-only batch never counts, got %d", got)
	}
	// A batch every formal member approved resets the streak.
	approved := []p.Review{invite,
		ans("r1", "approve", "", 2), ans("r2", "approve", "", 3)}
	streak := []p.Review{{Round: 0, Decision: "changes"}}
	streak = append(streak, approved...)
	if got := consecNoApprove(streak); got != 0 {
		t.Fatalf("a fully approved batch resets the streak, got %d", got)
	}
}

// TestResetStreakTruncatesOnlyOnSettlement: a specialist pass of its own
// scope and a partial object pass never clear a standing reset streak; a
// co-member restating the reset open holds it; only a unit that settles
// every standing reset truncates.
func TestResetStreakTruncatesOnlyOnSettlement(t *testing.T) {
	t.Parallel()
	resetRec := func(round int, id string) p.Review {
		return p.Review{Round: round, Decision: p.DecisionReset, Findings: []p.Finding{{ID: id, Severity: p.SeverityReset, Title: "x"}}}
	}
	settles := func(round int, kind string, ids ...string) p.Review {
		var fs []p.Finding
		for _, id := range ids {
			fs = append(fs, p.Finding{ID: id, Severity: p.SeverityReset, Status: p.StatusResolved, Basis: "b"})
		}
		r := p.Review{Round: round, Decision: "approve", Findings: fs}
		r.Kind = kind
		return r
	}
	// A specialist approval leaves the reset streak standing.
	rounds := []p.Review{resetRec(1, "F1"), settles(2, p.KindSpecialist, "F1")}
	if got := consecResets(rounds); got != 1 {
		t.Fatalf("a specialist approval must not truncate the reset streak, got %d", got)
	}
	// A partial object pass leaves it standing too.
	obj := settles(2, "", "F1")
	obj.Object = "design.md"
	rounds = []p.Review{resetRec(1, "F1"), obj}
	if got := consecResets(rounds); got != 1 {
		t.Fatalf("a partial object pass must not truncate the reset streak, got %d", got)
	}
	// A delivery approval that holds the reset open leaves it standing.
	held := p.Review{Round: 2, Decision: "changes", Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset}}}
	rounds = []p.Review{resetRec(1, "F1"), held}
	if got := consecResets(rounds); got != 1 {
		t.Fatalf("a round restating the reset open must not truncate, got %d", got)
	}
	// Only a settling delivery approval truncates.
	rounds = []p.Review{resetRec(1, "F1"), settles(2, "", "F1")}
	if got := consecResets(rounds); got != 0 {
		t.Fatalf("a settling delivery approval truncates the streak, got %d", got)
	}
	// Settling one of two standing resets leaves the other standing.
	rounds = []p.Review{resetRec(1, "F1"), resetRec(2, "F2"), settles(3, "", "F1")}
	if got := consecResets(rounds); got != 1 {
		t.Fatalf("a settlement truncates its own reset, the other stands, got %d", got)
	}
	rounds = append(rounds, settles(4, "", "F2"))
	if got := consecResets(rounds); got != 0 {
		t.Fatalf("settling the last standing reset truncates the streak, got %d", got)
	}
}

// TestResetStreakCountsReviewerStatedResets: a formal conclusion that
// states a design-reset finding stands in exactly the count the delivery
// gate replays — the breaker counts the resets the recorded history holds,
// not only the Lead's own reset records — and a settling delivery approval
// removes it again.
func TestResetStreakCountsReviewerStatedResets(t *testing.T) {
	t.Parallel()
	rounds := []p.Review{
		{Round: 1, Decision: "changes", Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Title: "systemic"}}},
	}
	if got := consecResets(rounds); got != 1 {
		t.Fatalf("a reviewer-stated reset finding must stand in the streak, got %d", got)
	}
	rounds = append(rounds, p.Review{Round: 2, Decision: "approve",
		Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Status: p.StatusResolved, Basis: "reworked"}}})
	if got := consecResets(rounds); got != 0 {
		t.Fatalf("a settling delivery approval must truncate the streak, got %d", got)
	}
}

// TestGuardDefaultsAndProjectOverride: unset thresholds keep the safe
// defaults — max_run_seconds has no default bound: unset or zero means no
// total-run limit; a project override wins over the node-level value for
// the job-level breakers; process-level thresholds stay node-level.
func TestGuardDefaultsAndProjectOverride(t *testing.T) {
	t.Parallel()
	g := resolveGuard(nil, p.Models{TimeoutSeconds: 90})
	if g.maxRun != 0 || g.maxReviews != defMaxReviews || g.maxResets != defMaxResets {
		t.Fatalf("unset guardrails must keep the safe defaults, no run bound: %+v", g)
	}
	if g.noProgress != defNoProgress || g.rotateBytes != defRotateKB<<10 {
		t.Fatalf("unset watchdog and rotation must keep the safe defaults: %+v", g)
	}
	g = resolveGuard(nil, p.Models{TimeoutSeconds: 90, MaxRunSeconds: 0})
	if g.maxRun != 0 {
		t.Fatalf("explicit max_run_seconds = 0 must mean no limit: %v", g.maxRun)
	}
	g = resolveGuard(nil, p.Models{TimeoutSeconds: 90, MaxRunSeconds: 60})
	if g.maxRun != time.Minute {
		t.Fatalf("explicit node max_run_seconds must be kept: %v", g.maxRun)
	}
	g = resolveGuard(&p.Guardrails{MaxRunSeconds: 60, MaxConsecReviews: 2},
		p.Models{MaxRunSeconds: 100000, MaxConsecReviews: 9, NoProgressSeconds: 30})
	if g.maxRun != time.Minute {
		t.Fatalf("project max_run_seconds must override the node value: %v", g.maxRun)
	}
	if g.maxReviews != 2 || g.maxResets != defMaxResets {
		t.Fatalf("project override must win per field: %+v", g)
	}
	if g.noProgress != 30*time.Second {
		t.Fatalf("no_progress_seconds stays node-level: %v", g.noProgress)
	}
}

// TestHaltPendingIgnoresUnlimitedBudget: with no total-run limit the
// budget breaker never fires, however long the run clock has been going —
// the convergence breakers and the member watchdog do the stopping.
func TestHaltPendingIgnoresUnlimitedBudget(t *testing.T) {
	t.Parallel()
	tm := &team{}
	tm.guard = guard{maxRun: 0}
	tm.budget.start = time.Now().Add(-100 * time.Hour)
	if tm.haltPending() != nil {
		t.Fatal("an unlimited budget must never trip the run-budget breaker")
	}
}
