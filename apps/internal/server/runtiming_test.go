package server

import (
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #677 口径 B: the decision's settled run time accumulates exactly the
// lease lifetimes — running and queue verification — and never the human
// waits, restarts or downtime after an expired lease. Settlement rides only
// the decision's existing atomic transition writes.

func runClock(base time.Time) func() time.Time {
	return func() time.Time { return base }
}

func TestRunSecondsSettlesOnPauseAndExcludesWaits(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j1, _ := ready(t, s)
	if j1.Issue.ID != "opaque" {
		t.Fatalf("unexpected issue %q", j1.Issue.ID)
	}
	// Round 1 runs ten minutes, then pauses: a human wait ends the lease.
	s.now = runClock(base.Add(10 * time.Minute))
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j1.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, s.projects["demo"], j1.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.RunSeconds != 600 {
		t.Fatalf("round 1 settled %d seconds, want 600", d.RunSeconds)
	}
	it, err := s.Item(ctx, "demo", j1.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "paused" || it.RunSeconds != 600 || it.RunStartedAt != nil {
		t.Fatalf("paused item: status %q run_seconds %d run_started_at %v", it.Status, it.RunSeconds, it.RunStartedAt)
	}

	// The pause never counts. Resume and run another five minutes.
	s.now = runClock(base.Add(15 * time.Minute))
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j1.Issue.ID, Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx); err != nil {
		t.Fatal(err)
	}
	s.now = runClock(base.Add(18 * time.Minute))
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j1.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(ctx, s.projects["demo"], j1.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.RunSeconds != 780 {
		t.Fatalf("two rounds settled %d seconds, want 780 (pauses excluded)", d.RunSeconds)
	}
}

func TestRunSecondsSurvivesRestartAndExpiryReplacement(t *testing.T) {
	t.Parallel()
	s, f, proj, dir := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j1, _ := ready(t, s)
	if err := s.started(j1.Claim); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, "demo", j1.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "running" || it.RunStartedAt == nil || !it.RunStartedAt.Equal(base) {
		t.Fatalf("running item must expose the live round's start: %+v", it.RunStartedAt)
	}
	// A restart keeps both the settled total and the live lease's claim
	// stamp: the running clock neither zeroes nor loses its start.
	s2, err := New(dir, []p.Project{proj}, map[string]p.Host{"demo": f}, true)
	if err != nil {
		t.Fatal(err)
	}
	s2.now = runClock(base.Add(30 * time.Second)) // still inside the ttl
	it, err = s2.Item(ctx, "demo", j1.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "running" || it.RunStartedAt == nil || !it.RunStartedAt.Equal(base) {
		t.Fatalf("after restart: status %q start %v", it.Status, it.RunStartedAt)
	}

	// The lease dies and a new claim replaces it well past the expiry line:
	// the reclaimed round settles at the lease's own boundary, never at the
	// replacement moment, so the downtime stays out of the total.
	s2.now = runClock(base.Add(10 * time.Minute))
	j2, err := s2.Claim(ctx)
	if err != nil || j2.Claim == "" {
		t.Fatal(j2, err)
	}
	d, err := readDecision(ctx, proj, j1.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.RunSeconds != 90 {
		t.Fatalf("expiry replacement settled %d seconds, want 90 (the lease's own ttl)", d.RunSeconds)
	}
	if err := s2.started(j2.Claim); err != nil {
		t.Fatal(err)
	}
	it, err = s2.Item(ctx, "demo", j1.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.RunSeconds != 90 || it.RunStartedAt == nil || !it.RunStartedAt.Equal(base.Add(10*time.Minute)) {
		t.Fatalf("replacement item: run_seconds %d start %v", it.RunSeconds, it.RunStartedAt)
	}
	// The replacement itself cannot have claimed the downtime.
	if l := s2.active[j2.Claim]; l == nil || !l.Until.Equal(base.Add(10*time.Minute).Add(ttl)) {
		t.Fatalf("replacement lease %+v", l)
	}
}

func TestRunSecondsSettledOncePerLease(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Unix(1700000000, 0).UTC()
	s.now = runClock(base)
	ctx := t.Context()

	j, _ := ready(t, s)
	s.now = runClock(base.Add(5 * time.Minute))
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, s.projects["demo"], j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.RunSeconds != 300 {
		t.Fatalf("settled %d, want 300", d.RunSeconds)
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
	if err != nil {
		t.Fatal(err)
	}
	if it.RunSeconds != 0 {
		t.Fatalf("negative record rendered %d, want 0", it.RunSeconds)
	}

	// A negative total never reduces a later legitimate round either.
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: "opaque", Action: "resume"}); err != nil {
		t.Fatal(err)
	}
	j, _ := ready(t, s)
	s.now = runClock(base.Add(2 * time.Minute))
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: j.Issue.ID, Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	d, err = readDecision(ctx, proj, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.RunSeconds != 120 {
		t.Fatalf("settlement after corrupt record: %d, want 120", d.RunSeconds)
	}
}
