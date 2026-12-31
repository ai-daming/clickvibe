package server

// The hosted-CI wait reads as its own fact, not a fault: the checks wait
// renders "等待 CI 检查完成，通过后自动合入" instead of the external-failure
// wording, its polling keeps a tighter schedule than the generic exponential
// backoff (never stretching to four minutes or more between checks), and the
// polling count still pauses the chain
// when the CI never finishes. A real external failure keeps the original
// fault wording and the original backoff untouched.

import (
	"strings"
	"testing"
	"time"
)

// The checks backoff keeps the polling tight: it never reaches four minutes
// between checks, and the non-checks kinds keep the original exponential
// schedule unchanged.
func TestChecksBackoffStaysShortAndOthersUnchanged(t *testing.T) {
	t.Parallel()
	for n := 1; n <= 12; n++ {
		if d := waitBackoff(n, "checks"); d <= 0 || d > 2*time.Minute {
			t.Fatalf("a checks wait must stay within two minutes: n=%d %v", n, d)
		}
	}
	for _, kind := range []string{"merge", "publish", "review", "close", "claim", "queue", "remote", "model"} {
		for n := 1; n <= 8; n++ {
			d := waitBackoff(n, kind)
			var want time.Duration
			if n == 1 {
				want = 30 * time.Second
			} else {
				want = time.Duration(1<<uint(n-1)) * 30 * time.Second
				if want > 16*time.Minute {
					want = 16 * time.Minute
				}
			}
			if d != want {
				t.Fatalf("the generic backoff of %q must keep its original schedule: n=%d got=%v want=%v", kind, n, d, want)
			}
		}
	}
}

// The checks wait line names the CI wait and the automatic merge, never the
// fault wording; every other kind keeps the external-failure wording.
func TestWaitLineChecksKindNamesCIWait(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 7, 14, 10, 0, 0, 0, time.UTC)
	checks := waitLine(&extWait{Kind: "checks", Reason: "hosted checks apps still running", Count: 2,
		Next: now.Add(waitBackoff(2, "checks"))})
	if !strings.Contains(checks, "等待 CI") || !strings.Contains(checks, "自动合入") || !strings.Contains(checks, "无需人工介入") {
		t.Fatalf("the checks wait line names the CI wait and the automatic merge: %q", checks)
	}
	if strings.Contains(checks, "外部服务暂时不可用") || strings.Contains(checks, "受阻") {
		t.Fatalf("the checks wait line must not read as a fault: %q", checks)
	}
	other := waitLine(&extWait{Kind: "merge", Reason: "github verify merge state: gh: HTTP 429", Count: 1,
		Next: now.Add(waitBackoff(1, "merge"))})
	if !strings.Contains(other, "外部服务暂时不可用") {
		t.Fatalf("a real external failure keeps the original fault wording: %q", other)
	}
	if strings.Contains(other, "等待 CI") {
		t.Fatalf("a non-checks wait must not render as a CI wait: %q", other)
	}
}

// A hosted-CI wait presents itself as waiting for CI — the channel wording
// carries no "当前受阻" and the item carries the checks wait kind — while a
// real external failure keeps the blocked wording.
func TestChecksWaitItemReadsAsCIWaitNotFault(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &waitMergeGate{gated: &gated{fixture: f, state: "pending"}}
	s.hosts[pr.Name] = gate
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "blocked" || it.WaitKind != "checks" {
		t.Fatalf("the hosted-CI wait carries the checks wait kind: %+v", it)
	}
	if reply := it.Reply(); strings.Contains(reply, "当前受阻") || strings.Contains(reply, "外部服务暂时不可用") {
		t.Fatalf("the channel push must not read as a fault for a CI wait: %q", reply)
	}
	if !strings.Contains(it.Reply(), "等待 CI") {
		t.Fatalf("the channel push names the CI wait: %q", it.Reply())
	}
	if !strings.Contains(it.Reply(), "等待 CI") {
		t.Fatalf("the channel push names the CI wait: %q", it.Reply())
	}
}

// A real external failure keeps the automatic-retry wording — never "当前
// 受阻" and no CI-wait kind on the item — and the reply renders the short
// transient summary instead of the raw English error.
func TestExternalFailureItemKeepsFaultWording(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	w := &waitPublish{fixture: f, fail: 1}
	s.hosts[pr.Name] = w
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	reply := it.Reply()
	if it.WaitKind == "checks" || strings.Contains(reply, "当前受阻") || strings.Contains(reply, "等待 CI") {
		t.Fatalf("a real external failure reads as an automatic wait: %+v %q", it, reply)
	}
	if !strings.Contains(reply, "无需人工介入") || !strings.Contains(reply, "+08:00") {
		t.Fatalf("the automatic wait names itself and its display-zone retry time: %q", reply)
	}
}

// A hosted-CI wait survives slow scheduling and pauses when it has run all
// of its automatic polls without clearing the gate.
func TestChecksWaitPausesAfterPollingBudget(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	gate := &waitMergeGate{gated: &gated{fixture: f, state: "pending"}}
	s.hosts[pr.Name] = gate
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	// The queue first services the wait well past its initial due time.
	advanceClock(t, s, 73*time.Minute)
	for n := 2; n <= maxCIWaitCount; n++ {
		if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
			t.Fatal(err, job)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		if d.Hold == "paused" || d.Wait == nil || !d.Wait.isCI() || d.Wait.Count != n {
			t.Fatalf("CI should remain pending at poll %d: hold=%q wait=%+v", n, d.Hold, d.Wait)
		}
		if next := d.Wait.Next.Sub(s.now()); next <= 0 || next > 2*time.Minute {
			t.Fatalf("poll %d has an invalid delay: %v", n, next)
		}
		advanceClock(t, s, waitBackoff(n, "checks")+time.Second)
	}
	// The last scheduled retry still sees pending CI and pauses the issue.
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatal(err, job)
	}
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Hold != "paused" || d.Wait == nil || d.Wait.Count != maxCIWaitCount+1 {
		t.Fatalf("an unfinishable CI wait pauses for a human: %+v", d)
	}
	if !strings.Contains(d.Detail, "人工") || !strings.Contains(d.Detail, "checks: pending") {
		t.Fatalf("the pause keeps the CI-wait cause and names the human handoff: %q", d.Detail)
	}
	// #1162: the exhausted CI budget reads as a long-running CI timeout,
	// distinct from an exhausted external-read fault budget.
	if !strings.Contains(d.Detail, "托管 CI 检查已连续查询") || strings.Contains(d.Detail, "自动等待") {
		t.Fatalf("the CI timeout names the long-running CI cause: %q", d.Detail)
	}
	if f.merges != 0 {
		t.Fatalf("nothing merged while CI stayed pending: %+v", f)
	}
}
