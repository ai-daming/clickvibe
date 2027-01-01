package server

// Issue #1162: the hosted-CI auto-wait window spans long CI runs. The
// budget arithmetic is verified on an isolated clock against
// computedWait — the single chain/count/backoff calculation the delivery
// chain uses — so the 45- and 90-minute boundaries are exact without any
// slow polling loop. The integration coverage of the pause/resume and
// green-continue behavior stays in the existing wait tests.

import (
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

var (
	ciPendingFailure = p.WaitFailure{Stage: "checks", Reason: "checks: pending"}
	ciFaultFailure   = p.WaitFailure{Stage: "checks", Reason: "github lookup pr: gh: HTTP 503: Service Unavailable"}
)

// Ninety consecutive pending verdicts never pause: each poll keeps the
// tight checks backoff (at most two minutes between checks), the whole
// window spans well past the ninety minutes a long hosted CI really
// takes, and only the pending verdict beyond the budget pauses.
func TestCIWaitBudgetSpansLongCIAndKeepsBackoff(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := &decision{}
	crossed45 := false
	for n := 1; n <= maxCIWaitCount; n++ {
		w, _, pause := computedWait(d, "checks", ciPendingFailure, proofUnknown, time.Time{}, false, false, now)
		if pause {
			t.Fatalf("the pending CI paused at poll %d, inside the long-CI window", n)
		}
		if back := w.Next.Sub(now); back <= 0 || back > 2*time.Minute {
			t.Fatalf("poll %d lost the tight checks backoff: %v", n, back)
		}
		d.Wait = w
		now = w.Next
		if !crossed45 && now.Sub(w.First) >= 45*time.Minute {
			crossed45 = true
		}
	}
	if !crossed45 {
		t.Fatalf("the schedule never reached the 45-minute mark: %v", now.Sub(d.Wait.First))
	}
	if span := now.Sub(d.Wait.First); span < 90*time.Minute {
		t.Fatalf("the pending verdicts span less than 90 minutes: %v", span)
	}
	w, _, pause := computedWait(d, "checks", ciPendingFailure, proofUnknown, time.Time{}, false, false, now)
	if !pause || w.Count != maxCIWaitCount+1 {
		t.Fatalf("the pending verdict beyond the budget pauses with its count: pause=%v count=%d", pause, w.Count)
	}
}

// A read fault during the CI wait arms its own six-fault budget and keeps
// the pending poll count until polling resumes; exhausting the fault
// budget pauses even with pending polls left, and a recovered read hands
// the count back to the CI polls — all on the old extWait JSON fields.
func TestCIFaultKeepsOwnBudgetWhileCIPollsHold(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := &decision{}
	for n := 1; n <= 3; n++ {
		w, _, pause := computedWait(d, "checks", ciPendingFailure, proofUnknown, time.Time{}, false, false, now)
		if pause {
			t.Fatalf("pending poll %d paused", n)
		}
		d.Wait = w
	}
	// The first fault swaps the count into its own budget and preserves
	// the pending polls.
	w, _, pause := computedWait(d, "checks", ciFaultFailure, proofUnknown, time.Time{}, true, false, now)
	if pause || !w.Fault || w.Count != 1 || w.CIPolls != 3 {
		t.Fatalf("the fault armed its own count and kept the pending polls: %+v", w)
	}
	d.Wait = w
	// Further faults accumulate on the fault budget only.
	for n := 2; n <= maxWaitCount; n++ {
		w, _, pause = computedWait(d, "checks", ciFaultFailure, proofUnknown, time.Time{}, true, false, now)
		if pause || w.Count != n || w.CIPolls != 3 {
			t.Fatalf("fault %d: pause=%v count=%d polls=%d", n, pause, w.Count, w.CIPolls)
		}
		d.Wait = w
	}
	// The fault budget exhausted with pending polls left still pauses.
	w, _, pause = computedWait(d, "checks", ciFaultFailure, proofUnknown, time.Time{}, true, false, now)
	if !pause || w.Count != maxWaitCount+1 || w.CIPolls != 3 {
		t.Fatalf("the seventh fault pauses with the pending polls kept: pause=%v count=%d polls=%d", pause, w.Count, w.CIPolls)
	}
	// A recovered read hands the count back to the pending polls on a
	// fresh segment of the CI schedule (from an unpaused record).
	now = now.Add(time.Minute)
	w, _, pause = computedWait(d, "checks", ciPendingFailure, proofUnknown, time.Time{}, false, false, now)
	if pause || w.Fault || w.CIPolls != 0 || w.Count != 4 {
		t.Fatalf("the recovered read resumed the CI polls: pause=%v %+v", pause, w)
	}
}

// A real hosted CI that stays pending past the 45-minute mark keeps the
// chain on its armed schedule — no pause, no early hold — and turns green
// into an automatic completion without any human resume.
func TestSlowCIKeepsWaitingPastFortyFiveMinutesThenCompletes(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &waitMergeGate{gated: &gated{fixture: f, state: "pending"}}
	s.hosts[pr.Name] = gate
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil || !d.Wait.isCI() || d.Wait.Approval {
		t.Fatalf("the pending CI armed a plain checks wait: %+v", d)
	}
	// Drive the real claim pass across the 45-minute mark on the armed
	// schedule alone: the simulated clock moves to each persisted due time.
	for s.now().Sub(d.Wait.First) < 45*time.Minute {
		advanceClock(t, s, d.Wait.Next.Sub(s.now())+time.Second)
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatal(err, job)
		}
		d = readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Hold == "paused" || d.Wait == nil || !d.Wait.isCI() || d.Wait.Fault {
			t.Fatalf("the slow CI left the automatic wait inside the window: hold=%q wait=%+v", d.Hold, d.Wait)
		}
	}
	if d.Wait.Count <= 1 {
		t.Fatalf("the chain polled across the window: %+v", d.Wait)
	}
	// CI turns green: the next due pass completes the delivery on its own.
	gate.state = ""
	advanceClock(t, s, d.Wait.Next.Sub(s.now())+time.Second)
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	if f.merges != 1 || f.closes != 1 {
		t.Fatalf("the delivery completed without a human resume: %+v", f)
	}
	d = readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait != nil || (d.Hold != "" && d.Hold != "closed") {
		t.Fatalf("the completed delivery cleared its wait: hold=%q wait=%+v", d.Hold, d.Wait)
	}
}
