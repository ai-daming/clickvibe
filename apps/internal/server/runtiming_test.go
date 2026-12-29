package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #677 口径 B: the decision's settled run time accumulates actual
// execution — Team rounds from the start event, merge-queue verification
// from its mechanical dispatch lease — never the starting phase, Lead
// questions, paused/needs_input/blocked holds, queue positions or downtime
// after a lease expired. Settlement is persisted before lease removal and
// is idempotent across save failures, restarts and late renewals.

func runClock(base time.Time) func() time.Time {
	return func() time.Time { return base }
}

// renewTo advances the fake clock in heartbeat steps, renewing the live
// lease like a real Runner does every 12 seconds. This keeps the lease
// live while only the test's measured execution advances.
func renewTo(t *testing.T, s *Server, key string, target time.Time) {
	t.Helper()
	now := s.now()
	for now.Before(target) {
		step := 30 * time.Second
		if rem := target.Sub(now); rem < step {
			step = rem
		}
		now = now.Add(step)
		s.now = runClock(now)
		if err := s.tick(t.Context(), key, runnerIdentity{}); err != nil {
			t.Fatalf("renew %s at %v: %v", key, now, err)
		}
	}
}

func TestRunSecondsStartingIsNotCountedAndStartBeginsClock(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, _ := ready(t, s)
	// The claim alone is the starting phase: no execution accrues.
	renewTo(t, s, j.Claim, base.Add(5*time.Minute))
	it, err := s.Item(ctx, "demo", j.Issue.ID)
	if err != nil || it.Status != "starting" || it.RunSeconds != 0 || it.RunStartedAt != nil {
		t.Fatalf("starting item accrued work: %+v %v", it, err)
	}
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, s.projects["demo"], j.Issue.ID)
	if err != nil || d.RunSeconds != 0 {
		t.Fatalf("starting phase settled %d, want 0 (%v)", d.RunSeconds, err)
	}

	// Resume, claim and spend time starting; only the Team's start event
	// opens the execution clock.
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	s.now = runClock(base.Add(6 * time.Minute))
	j2, _ := ready(t, s)
	renewTo(t, s, j2.Claim, base.Add(8*time.Minute))
	if it, err := s.Item(ctx, "demo", j2.Issue.ID); err != nil || it.Status != "starting" || it.RunSeconds != 0 || it.RunStartedAt != nil {
		t.Fatalf("second starting phase accrued work: %+v %v", it, err)
	}
	if err := s.started(j2.Claim); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j2.Claim, base.Add(10*time.Minute))
	it, err = s.Item(ctx, "demo", j2.Issue.ID)
	if err != nil || it.Status != "running" || it.RunSeconds != 0 || it.RunStartedAt == nil || !it.RunStartedAt.Equal(base.Add(8*time.Minute)) {
		t.Fatalf("running item must expose the start instant: %+v %v", it, err)
	}
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j2.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(ctx, s.projects["demo"], j2.Issue.ID)
	if err != nil || d.RunSeconds != 120 {
		t.Fatalf("only started time must settle: %d, want 120 (%v)", d.RunSeconds, err)
	}
}

func TestRunSecondsQuestionStopsAndAnswerResumes(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(5*time.Minute))
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "ask", Text: "choose one", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, "demo", j.Issue.ID)
	if err != nil || it.Status != "running" || it.QuestionID != "ask" || it.RunSeconds != 300 || it.RunStartedAt != nil {
		t.Fatalf("an open Lead question must stop the clock: %+v %v", it, err)
	}
	// Waiting for the answer accrues nothing even though the lease is kept.
	renewTo(t, s, j.Claim, base.Add(15*time.Minute))
	it, err = s.Item(ctx, "demo", j.Issue.ID)
	if err != nil || it.RunSeconds != 300 || it.RunStartedAt != nil {
		t.Fatalf("question wait accrued work: %+v %v", it, err)
	}
	if err := s.Log(ctx, j.Claim, p.Event{ID: "answer-ask", Kind: "answered", Agent: "lead", Role: "lead", To: "ask"}); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(19*time.Minute))
	it, err = s.Item(ctx, "demo", j.Issue.ID)
	if err != nil || it.QuestionID != "" || it.RunSeconds != 300 || it.RunStartedAt == nil || !it.RunStartedAt.Equal(base.Add(15*time.Minute)) {
		t.Fatalf("answered question must resume from the answer instant: %+v %v", it, err)
	}
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, s.projects["demo"], j.Issue.ID)
	if err != nil || d.RunSeconds != 540 {
		t.Fatalf("question round settled %d, want 540 (300 + 240, wait excluded) (%v)", d.RunSeconds, err)
	}
}

func TestRunSecondsQueueVerificationExcludesQueueWait(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, r := readyFor(t, s, "opaque", "one.txt")
	advance(t, f, pr, "base0", "0")
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// The candidate waits in the lane with no lease: that queue position
	// never accrues execution time.
	s.now = runClock(base.Add(10 * time.Minute))
	it, err := s.Item(ctx, "demo", "opaque")
	if err != nil || it.RunSeconds != 0 || it.RunStartedAt != nil {
		t.Fatalf("queue wait accrued work: %+v %v", it, err)
	}
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil || vj.Issue.ID != "opaque" {
		t.Fatalf("queue verification dispatch: %+v %v", vj, err)
	}
	it, err = s.Item(ctx, "demo", "opaque")
	if err != nil || it.RunStartedAt == nil || !it.RunStartedAt.Equal(base.Add(10*time.Minute)) {
		t.Fatalf("queue verification must count from dispatch: %+v %v", it, err)
	}
	renewTo(t, s, vj.Claim, base.Add(14*time.Minute))
	if err := s.Finish(ctx, vj.Claim, p.Result{Status: "failed", Summary: "queue verify: conflict in one.txt"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, "opaque")
	if err != nil || d.RunSeconds != 240 {
		t.Fatalf("queue verification settled %d, want 240 (queue wait excluded) (%v)", d.RunSeconds, err)
	}
}

func TestRunSecondsQueueSuccessfulVerificationCountsOnlyItsRound(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, r := parkOne(t, s, f, pr)
	// Simulate a long lane wait with no lease: it must not count.
	s.now = runClock(base.Add(10 * time.Minute))
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatalf("queue dispatch: %+v %v", vj, err)
	}
	syn := synth(t, pr, vj.Base, r.Head, vj.Branch)
	renewTo(t, s, vj.Claim, base.Add(12*time.Minute))
	if err := s.Finish(ctx, vj.Claim, verifyResult(r, syn)); err != nil {
		t.Fatal(err)
	}
	if f.merges != 1 || f.closes != 1 || !f.issues[0].Closed {
		t.Fatalf("queue synthesis did not merge: %+v", f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.RunSeconds != 120 {
		t.Fatalf("queue merge settled %d, want 120 (lane wait excluded) (%v)", d.RunSeconds, err)
	}
}

func TestRunSecondsQueueExpiryTruncatesAtLeaseBoundary(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	parkOne(t, s, f, pr)
	vj, err := s.Claim(ctx)
	if err != nil || vj.Queue == nil {
		t.Fatalf("queue dispatch: %+v %v", vj, err)
	}
	// The verification lease expires at +ttl; an expiry reclaim settles
	// only up to that boundary, never through downtime to the scan time.
	s.now = runClock(base.Add(10 * time.Minute))
	if err := s.dropLease(vj.Claim); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, "opaque")
	if err != nil || d.RunSeconds != int(ttl/time.Second) {
		t.Fatalf("expiry reclaim settled %d, want %d (%v)", d.RunSeconds, int(ttl/time.Second), err)
	}
}

func TestRunSecondsLateRenewalExcludesExpiredGap(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	// Renew normally at +30s: the lease now expires at +120s.
	s.now = runClock(base.Add(30 * time.Second))
	if err := s.tick(ctx, j.Claim, runnerIdentity{id: "r1", name: "r1"}); err != nil {
		t.Fatal(err)
	}
	// The Team was away until +10m; a late renewal resumes at +10m and
	// charges the old segment only through the latest expiry (+120s).
	s.now = runClock(base.Add(10 * time.Minute))
	if err := s.tick(ctx, j.Claim, runnerIdentity{id: "r1", name: "r1"}); err != nil {
		t.Fatalf("late renewal: %v", err)
	}
	l, ok := s.leaseSnapshot(j.Claim)
	if !ok || l.RunSeconds != 120 || l.RunAt.IsZero() || !l.RunAt.Equal(base.Add(10*time.Minute)) {
		t.Fatalf("late renewal segment: %+v", l)
	}
	d, err := readDecision(ctx, s.projects["demo"], j.Issue.ID)
	if err != nil || d.RunSeconds != 0 {
		t.Fatalf("a heartbeat must not write decision time: %+v %v", d, err)
	}
	s.now = runClock(base.Add(10*time.Minute + 30*time.Second))
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(ctx, s.projects["demo"], j.Issue.ID)
	if err != nil || d.RunSeconds != 150 {
		t.Fatalf("late renewal round settled %d, want 150 (gap excluded) (%v)", d.RunSeconds, err)
	}
}

func TestRunSecondsReleaseAfterExpiryTruncatesAtUntil(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	open, err := s.Item(ctx, "demo", j.Issue.ID)
	if err != nil || open.RunUntil == nil || !open.RunUntil.Equal(base.Add(ttl)) {
		t.Fatalf("live clock lacks lease boundary: %+v %v", open, err)
	}
	s.now = runClock(base.Add(10 * time.Minute))
	stopped, err := s.Item(ctx, "demo", j.Issue.ID)
	if err != nil || stopped.RunStartedAt != nil || stopped.RunUntil != nil || stopped.RunSeconds != int(ttl/time.Second) {
		t.Fatalf("expired clock before settlement: %+v %v", stopped, err)
	}
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, s.projects["demo"], j.Issue.ID)
	if err != nil || d.RunSeconds != int(ttl/time.Second) {
		t.Fatalf("release after expiry settled %d, want %d (%v)", d.RunSeconds, int(ttl/time.Second), err)
	}
	if _, ok := s.leaseSnapshot(j.Claim); ok {
		t.Fatal("released lease must be gone")
	}
}

func TestRunSecondsSurvivesRestartAndResumesOpenRound(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, err := s.Claim(context.WithValue(ctx, claimRunnerKey{}, runnerIdentity{id: "first-runner"}))
	if err != nil || j.Claim == "" {
		t.Fatalf("first runner claim: %+v %v", j, err)
	}
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(5*time.Minute))
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	s2, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	s2.now = runClock(base.Add(time.Hour))
	it, err := s2.Item(ctx, "demo", j.Issue.ID)
	if err != nil || it.Status != "paused" || it.RunSeconds != 300 || it.RunStartedAt != nil {
		t.Fatalf("settled total lost across restart: %+v %v", it, err)
	}
	if err := s2.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	j2, err := s2.Claim(context.WithValue(ctx, claimRunnerKey{}, runnerIdentity{id: "second-runner"}))
	if err != nil || j2.Claim == "" || j2.Claim == j.Claim {
		t.Fatalf("second runner claim: %+v %v", j2, err)
	}
	if err := s2.started(j2.Claim); err != nil {
		t.Fatal(err)
	}
	// Restart in the middle of a running round keeps the open segment.
	s2.now = runClock(base.Add(time.Hour + 40*time.Second))
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = runClock(base.Add(time.Hour + 50*time.Second))
	it, err = restarted.Item(ctx, "demo", j.Issue.ID)
	if err != nil || it.Status != "running" || it.RunSeconds != 300 || it.RunStartedAt == nil || !it.RunStartedAt.Equal(base.Add(time.Hour)) {
		t.Fatalf("open running round lost across restart: %+v %v", it, err)
	}
	renewTo(t, restarted, j2.Claim, base.Add(time.Hour+2*time.Minute))
	if err := restarted.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, restarted.projects["demo"], j.Issue.ID)
	if err != nil || d.RunSeconds != 420 {
		t.Fatalf("round across restart settled %d, want 420 (%v)", d.RunSeconds, err)
	}
	want := []settledRun{
		{Session: p.RunSession(j.Claim), Seconds: 300},
		{Session: p.RunSession(j2.Claim), Seconds: 120},
	}
	if !slices.Equal(d.RunRounds, want) {
		t.Fatalf("persisted runner rounds = %+v, want %+v", d.RunRounds, want)
	}
}

func TestRunSecondsExcludesNeedsInputAndBlockedDependency(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()
	f.issues = append(f.issues, p.Issue{ID: "blocked", Title: "needs dep", Body: "Depends-on: #opaque"})

	j, r := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(2*time.Minute))
	r.Status = "needs_input"
	r.Summary = "waiting for the user's answer"
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// Waiting for input never accrues time.
	s.now = runClock(base.Add(30 * time.Minute))
	it, err := s.Item(ctx, "demo", j.Issue.ID)
	if err != nil || it.Status != "needs_input" || it.RunSeconds != 120 || it.RunStartedAt != nil {
		t.Fatalf("needs_input wait accrued work: %+v %v", it, err)
	}
	blocked, err := s.Item(ctx, "demo", "blocked")
	if err != nil || blocked.RunSeconds != 0 || blocked.RunStartedAt != nil {
		t.Fatalf("blocked dependency accrued work: %+v %v", blocked, err)
	}
}

func TestRunSecondsSettlesOncePerLease(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(5*time.Minute))
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, s.projects["demo"], j.Issue.ID)
	if err != nil || d.RunSeconds != 300 {
		t.Fatalf("settled %d, want 300 (%v)", d.RunSeconds, err)
	}
	// A replayed release finds no lease and cannot count the round again,
	// no matter how far the clock moves.
	s.now = runClock(base.Add(time.Hour))
	if err := s.release(ctx, j.Claim, j.Issue, &d); err != nil {
		t.Fatal(err)
	}
	if d.RunSeconds != 300 {
		t.Fatalf("replayed release re-settled: %d", d.RunSeconds)
	}
	// Recreating the exact same round token (a crash after the decision
	// save before lease removal) is idempotent as well.
	saved := lease{Job: j, Started: true, RunTracked: true, RunAt: base, Until: base.Add(ttl), Released: true}
	if _, err := s.settleRunDecision(ctx, s.projects["demo"], j.Issue.ID, &saved, base.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(ctx, s.projects["demo"], j.Issue.ID)
	want := []settledRun{{Session: p.RunSession(j.Claim), Seconds: 300}}
	if err != nil || d.RunSeconds != 300 || !slices.Equal(d.RunRounds, want) {
		t.Fatalf("same round token double-counted: %d (%v)", d.RunSeconds, err)
	}
}

func TestRunSecondsRestartLateRenewalResumesWithFreshToken(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(3*time.Minute))
	l, ok := s.leaseSnapshot(j.Claim)
	if !ok {
		t.Fatal("missing live lease")
	}
	// Simulate the decision save completing while the lease file survives
	// (a failed removal or a crash before removal).
	if _, err := s.settleRunDecision(ctx, pr, j.Issue.ID, &l, base.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.RunSeconds != 180 {
		t.Fatalf("first round settled %d, want 180 (%v)", d.RunSeconds, err)
	}
	// Restart after the lease expired, then late-renew: the already
	// settled segment is not repeated, the expired gap is dropped, and
	// continuation time counts under a fresh token.
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = runClock(base.Add(10 * time.Minute))
	if err := restarted.tick(ctx, j.Claim, runnerIdentity{id: "r1", name: "r1"}); err != nil {
		t.Fatalf("late renewal after restart: %v", err)
	}
	l, ok = restarted.leaseSnapshot(j.Claim)
	if !ok || l.RunSeconds != 0 || l.RunID == "" || l.RunID == j.Claim || l.RunAt.IsZero() || !l.RunAt.Equal(base.Add(10*time.Minute)) {
		t.Fatalf("late renewal must rotate to a fresh continuation token: %+v", l)
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || d.RunSeconds != 180 {
		t.Fatalf("late renewal rewrote the settled total: %d (%v)", d.RunSeconds, err)
	}
	renewTo(t, restarted, j.Claim, base.Add(12*time.Minute))
	if err := restarted.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(ctx, pr, j.Issue.ID)
	want := []settledRun{{Session: p.RunSession(j.Claim), Seconds: 300}}
	if err != nil || d.RunSeconds != 300 || !slices.Equal(d.RunRounds, want) {
		t.Fatalf("continued round settled %d, want 300 (%v)", d.RunSeconds, err)
	}
}

func TestRunSecondsClampsIllegalRecords(t *testing.T) {
	t.Parallel()
	s, _, proj, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	// A corrupt legacy total never subtracts and never renders negative.
	d := decision{Hold: "paused", RunSeconds: -5}
	if err := d.save(ctx, proj, "opaque"); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, "demo", "opaque")
	if err != nil || it.RunSeconds != 0 {
		t.Fatalf("negative record rendered %d, want 0 (%v)", it.RunSeconds, err)
	}
	// A negative total never reduces a later legitimate round either.
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: "opaque", Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(2*time.Minute))
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(ctx, proj, j.Issue.ID)
	if err != nil || d.RunSeconds != 120 {
		t.Fatalf("settlement after corrupt record: %d, want 120 (%v)", d.RunSeconds, err)
	}
}

func TestRunSecondsSaveFailureIsRecoveredAndNotDuplicated(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, r := ready(t, s)
	r.Status = "failed"
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	// A failed result for an edited issue releases without a state save;
	// all three bounded settlement attempts fail and leave a revoked lease
	// residue carrying the round rather than losing it.
	renewTo(t, s, j.Claim, base.Add(5*time.Minute))
	f.issues[0].Body = "goal edited while running"
	s.runSaveFault = func(string, string) error { return errors.New("decision store unavailable") }
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatalf("settlement failure must not fail delivery: %v", err)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.RunSeconds != 0 {
		t.Fatalf("failed save unexpectedly persisted timing: %+v %v", d, err)
	}
	l, ok := s.leaseSnapshot(j.Claim)
	if !ok || !l.Released || l.RunSeconds != 0 || l.RunAt.IsZero() {
		t.Fatalf("failed save lost the round lease residue: %+v ok=%v", l, ok)
	}
	// Once the decision store recovers and the Server restarts, startup
	// recovery settles the residue exactly once at the release boundary
	// (not the later clock) and removes the revoked lease.
	restarted, err := New(root, []p.Project{pr}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = runClock(base.Add(time.Hour))
	d, err = readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.RunSeconds != 300 {
		t.Fatalf("recovered settlement %d, want 300 (%v)", d.RunSeconds, err)
	}
	if l, ok := restarted.leaseSnapshot(j.Claim); ok {
		t.Fatalf("recovered lease residue still active: %+v", l)
	}
	// The next claim starts a fresh round; the recovered total is not
	// counted again even if the claim scan runs immediately.
	next, err := restarted.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatalf("post-recovery claim: %+v %v", next, err)
	}
	d, err = readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.RunSeconds != 300 {
		t.Fatalf("post-recovery total changed: %d (%v)", d.RunSeconds, err)
	}
}

func TestRunSecondsRetriesTransientSaveAndRejectsStaleDecision(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, _ := ready(t, s)
	if err := s.started(j.Claim); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(3*time.Minute))
	attempts := 0
	s.runSaveFault = func(string, string) error {
		attempts++
		if attempts == 1 {
			return errors.New("transient CAS failure")
		}
		return nil
	}
	if err := s.dropLease(j.Claim); err != nil {
		t.Fatal(err)
	}
	if attempts != 2 {
		t.Fatalf("expected one retry after failure, got %d attempts", attempts)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.RunSeconds != 180 {
		t.Fatalf("retried settlement %d, want 180 (%v)", d.RunSeconds, err)
	}
	// An old in-memory decision revision cannot overwrite the settled
	// total: the CAS save is refused and the persisted value survives.
	stale := decision{RunSeconds: 0}
	if err := stale.save(ctx, pr, j.Issue.ID); err == nil {
		t.Fatal("stale decision revision overwrote the settlement")
	}
	d, err = readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.RunSeconds != 180 {
		t.Fatalf("settled total changed after stale save: %d (%v)", d.RunSeconds, err)
	}
}
