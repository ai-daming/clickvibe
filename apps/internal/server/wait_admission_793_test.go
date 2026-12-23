package server

// #793: an auto-wait handed back by the Team must describe the issue's
// current admission, not the claim-time snapshot. A confirmed exclusion
// label explains why a due retry cannot claim and never presents the
// backoff as a guaranteed continuation; a failed eligibility read stays
// unknown; a normally claimable issue keeps its schedule and re-claims.

import (
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const waitCause503 = "HTTP 503: upstream read unavailable"

func waitClaim(t *testing.T, s *Server) p.Job {
	t.Helper()
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatalf("claim: %+v %v", j, err)
	}
	return j
}

func waitHandback(t *testing.T, s *Server, j p.Job) {
	t.Helper()
	if err := s.Finish(t.Context(), j.Claim, p.Result{Status: "wait", Summary: waitCause503}); err != nil {
		t.Fatal(err)
	}
}

// The #695 order: the issue is claimed, the exclusion label is added
// during the run, then a transient read failure hands the run back as an
// auto-wait. The handoff note names the exclusion, the issue detail keeps
// explaining it for the historical wait, and a due backoff never claims.
func TestWaitHandoffExclusionDuringRun(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j := waitClaim(t, s)
	f.issues[0].Labels = []string{"clickvibe:ignore"} // added mid-run
	waitHandback(t, s, j)
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if d.Wait == nil {
		t.Fatal("the wait must stay armed")
	}
	if !strings.Contains(d.Detail, "排除标签 clickvibe:ignore") || !strings.Contains(d.Detail, "不会自动重新领取") {
		t.Fatalf("the handoff note states the confirmed exclusion: %q", d.Detail)
	}
	if !strings.Contains(d.Detail, "外部服务暂时不可用") {
		t.Fatalf("the note keeps the wait reason: %q", d.Detail)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "blocked" || it.WaitNext != nil || it.WaitKind != "" {
		t.Fatalf("an excluded wait promises no due continuation: %+v", it)
	}
	if !strings.Contains(it.Detail, "排除标签 clickvibe:ignore") {
		t.Fatalf("the issue detail explains the current exclusion: %q", it.Detail)
	}
	// At and after the due moment the claim pass refuses: the backoff
	// expiry never overrides the label exclusion.
	now := d.Wait.Next.Add(time.Minute)
	s.now = func() time.Time { return now }
	if j2, err := s.Claim(ctx); err != nil || j2.Claim != "" {
		t.Fatalf("an excluded issue must not re-claim at the due moment: %+v %v", j2, err)
	}
	// Removing the label resumes per the existing rules: no wait repair.
	f.issues[0].Labels = nil
	j2 := waitClaim(t, s)
	if j2.Issue.ID != j.Issue.ID {
		t.Fatalf("the resumed claim serves the same issue: %+v", j2)
	}
	if d2 := readDecisionOr(t, ctx, pr, j.Issue.ID); d2.Wait == nil || d2.Wait.Count != 1 {
		t.Fatalf("the resume keeps the armed wait record: %+v", d2)
	}
}

// The exclusion arrives only after the wait is armed (a normal wait at
// handoff). The persisted note stays the plain wait line; the queryable
// detail switches to the exclusion explanation the moment the fresh state
// carries the label, and back to the automatic wait after removal.
func TestWaitDetailTracksCurrentLabels(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	waitHandback(t, s, waitClaim(t, s))
	d := readDecisionOr(t, ctx, pr, "opaque")
	if !strings.Contains(d.Detail, "正在自动退避重试") {
		t.Fatalf("a claimable wait keeps the automatic line: %q", d.Detail)
	}
	it, err := s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "blocked" || it.WaitKind == "" || it.WaitNext == nil || !strings.Contains(it.Detail, "正在自动退避重试") {
		t.Fatalf("a claimable wait reads as an automatic wait with its schedule: %+v", it)
	}
	f.issues[0].Labels = []string{"draft"}
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "blocked" || it.WaitNext != nil || !strings.Contains(it.Detail, "排除标签 draft") {
		t.Fatalf("a historical wait reads through the current labels: %+v", it)
	}
	f.issues[0].Labels = nil
	it, err = s.Item(ctx, pr.Name, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	if it.WaitKind == "" || it.WaitNext == nil || !strings.Contains(it.Detail, "正在自动退避重试") {
		t.Fatalf("removing the label restores the automatic reading: %+v", it)
	}
	// At the due moment the claim resumes without any record repair.
	s.now = func() time.Time { return d.Wait.Next.Add(time.Minute) }
	if j, err := s.Claim(ctx); err != nil || j.Claim == "" {
		t.Fatalf("the due claim resumes a claimable wait: %+v %v", j, err)
	}
}

// A failed eligibility read at handoff stays unknown: neither a confirmed
// exclusion nor a guaranteed recovery, with a bounded redacted diagnostic.
func TestWaitHandoffLookupFailedStaysUnknown(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j := waitClaim(t, s)
	f.failGet = 1 // the handoff eligibility read fails
	waitHandback(t, s, j)
	d := readDecisionOr(t, ctx, pr, j.Issue.ID)
	if !strings.Contains(d.Detail, "无法确认") || !strings.Contains(d.Detail, "外部服务暂时不可用") {
		t.Fatalf("the unknown handoff names its uncertainty and keeps the cause: %q", d.Detail)
	}
	if strings.Contains(d.Detail, "排除标签") || strings.Contains(d.Detail, "不会自动重新领取") {
		t.Fatalf("a failed read never reports a confirmed exclusion: %q", d.Detail)
	}
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "blocked" || it.WaitKind == "" || it.WaitNext == nil {
		t.Fatalf("an unknown admission keeps the automatic schedule reading: %+v", it)
	}
	// The due claim still resumes a claimable issue.
	s.now = func() time.Time { return d.Wait.Next.Add(time.Minute) }
	if j2, err := s.Claim(ctx); err != nil || j2.Claim == "" {
		t.Fatalf("the due claim resumes: %+v %v", j2, err)
	}
}
