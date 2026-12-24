package server

// #793: an auto-wait handed back by the Team must describe the issue's
// current admission, not the claim-time snapshot. A confirmed exclusion
// label explains why a due retry cannot claim and never presents the
// backoff as a guaranteed continuation; a failed eligibility read stays
// unknown; a normally claimable issue keeps its schedule and re-claims.

import (
	"strings"
	"sync"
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

// The Feishu retry notification body is the item's Reply text emitted by
// Server.release — rendered from the stale claim-time issue copy through
// releaseItem: trace all three handoff shapes through that actual path, so
// the wording a user actually receives is checked, not just the stored fields.
func TestWaitHandoffReplyNotificationShapes(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T, labels []string, failGet int) p.Item {
		t.Helper()
		s, f, _, _ := setup(t, false)
		j := waitClaim(t, s)
		f.issues[0].Labels = labels
		f.failGet = failGet
		waitHandback(t, s, j)
		d := readDecisionOr(t, t.Context(), s.projects["demo"], j.Issue.ID)
		return s.releaseItem("demo", j.Issue, &d)
	}
	// Confirmed exclusion: the notification names the exclusion, keeps the
	// wait cause, and never carries the due-retry sentence.
	it := build(t, []string{"clickvibe:ignore"}, 0)
	if it.Status != "blocked" || it.WaitNext != nil || it.WaitKind != "" {
		t.Fatalf("an excluded handoff announces no schedule: %+v", it)
	}
	text := it.Reply()
	if !strings.Contains(text, "排除标签 clickvibe:ignore") || !strings.Contains(text, "不会自动重新领取") ||
		strings.Contains(text, "将于") || strings.Contains(text, "自动重试，无需人工介入") {
		t.Fatalf("the excluded notification states the exclusion without a promise: %q", text)
	}
	// Unknown: the uncertainty leads, no schedule sentence either way.
	it = build(t, nil, 1)
	text = it.Reply()
	if !strings.Contains(text, "无法确认") || strings.Contains(text, "将于") ||
		strings.Contains(text, "不会自动重新领取") {
		t.Fatalf("the unknown notification stays uncertain without a promise: %q", text)
	}
	// Normal eligibility: the notification keeps the backoff reason and the
	// automatic retry schedule, and the due claim re-claims.
	it = build(t, nil, 0)
	if it.Status != "blocked" || it.WaitKind == "" || it.WaitNext == nil {
		t.Fatalf("a claimable handoff keeps the automatic reading: %+v", it)
	}
	text = it.Reply()
	if !strings.Contains(text, "正在自动退避重试") || !strings.Contains(text, "将于") || !strings.Contains(text, "自动重试") {
		t.Fatalf("the claimable notification keeps the retry schedule: %q", text)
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
	if !strings.Contains(d.Detail, waitCause503) {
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
	// The uncertainty leads the line and the schedule stays unsaid: the
	// release announcement must not re-render a due-retry promise over a
	// handoff whose eligibility read never confirmed (the claim-time copy
	// read claimable). The line stays within the render budget.
	if !strings.HasPrefix(d.Detail, "外部服务暂时不可用，已自动退避（第 1 次）；领取资格暂时无法确认，到期重试以实际领取结果为准：") {
		t.Fatalf("the unknown line states its uncertainty up front: %q", d.Detail)
	}
	if r := []rune(d.Detail); len(r) > waitBudget {
		t.Fatalf("the unknown line stays within the budget: %d runes", len(r))
	}
	// A fresh read re-derives the admission (#793): the lookup here
	// recovers against a claimable issue, so the item renders the
	// automatic wait with its schedule — never a replayed uncertainty.
	it, err := s.Item(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != "blocked" || it.WaitKind == "" || it.WaitNext == nil ||
		!strings.Contains(it.Detail, "正在自动退避重试") || strings.Contains(it.Detail, "无法确认") {
		t.Fatalf("a recovered lookup renders the automatic reading, not the uncertainty: %+v", it)
	}
	// The due claim still resumes a claimable issue.
	s.now = func() time.Time { return d.Wait.Next.Add(time.Minute) }
	if j2, err := s.Claim(ctx); err != nil || j2.Claim == "" {
		t.Fatalf("the due claim resumes: %+v %v", j2, err)
	}
}

// F1: the handoff annotation is not a persisted state the reads replay —
// every fresh read re-derives the admission from the live labels, and the
// release announcement (the only render from the stale claim-time copy)
// keeps the annotated wording. Both arms drive the actual Finish → release
// path and end with a due claim on the armed schedule.
func TestWaitFreshReadsHonorCurrentLabelsAfterHandoff(t *testing.T) {
	t.Parallel()
	sink := func(t *testing.T, s *Server) func() []string {
		t.Helper()
		var mu sync.Mutex
		var msgs []string
		s.OnIssueMessage(func(it p.Item, c p.Comment) {
			mu.Lock()
			msgs = append(msgs, c.Text)
			mu.Unlock()
		})
		return func() []string {
			mu.Lock()
			defer mu.Unlock()
			return msgs
		}
	}

	// Excluded at handoff: the release announcement names the exclusion
	// without a due-retry promise; the fresh Item read renders the same
	// exclusion; removing the label restores the automatic reading with
	// its schedule, and the due claim re-claims.
	t.Run("excluded", func(t *testing.T) {
		t.Parallel()
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		msgs := sink(t, s)
		j := waitClaim(t, s)
		f.issues[0].Labels = []string{"clickvibe:ignore"} // added mid-run
		waitHandback(t, s, j)
		waitText := func() string {
			for i := 0; i < 100; i++ {
				if m := msgs(); len(m) > 0 {
					return strings.Join(m, "\n")
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("no release announcement arrived")
			return ""
		}()
		if !strings.Contains(waitText, "排除标签 clickvibe:ignore") || !strings.Contains(waitText, "不会自动重新领取") ||
			strings.Contains(waitText, "将于") {
			t.Fatalf("the excluded release announcement keeps the exclusion without a promise: %q", waitText)
		}
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if it.Status != "blocked" || it.WaitNext != nil || !strings.Contains(it.Detail, "排除标签 clickvibe:ignore") {
			t.Fatalf("the fresh read honors the current labels: %+v", it)
		}
		f.issues[0].Labels = nil // the exclusion is lifted mid-backoff
		it, err = s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if it.WaitKind == "" || it.WaitNext == nil || !strings.Contains(it.Detail, "正在自动退避重试") {
			t.Fatalf("removing the label restores the automatic reading without record repair: %+v", it)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		s.now = func() time.Time { return d.Wait.Next.Add(time.Minute) }
		if j2, err := s.Claim(ctx); err != nil || j2.Claim == "" || j2.Issue.ID != j.Issue.ID {
			t.Fatalf("the due claim resumes the recovered issue: %+v %v", j2, err)
		}
	})

	// Unknown at handoff: the release announcement stays uncertain without
	// a promise either way; once a fresh read succeeds against a claimable
	// issue, the automatic reading and its schedule return and the due
	// claim resumes.
	t.Run("unknown-recovers", func(t *testing.T) {
		t.Parallel()
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		msgs := sink(t, s)
		j := waitClaim(t, s)
		f.failGet = 1 // the handoff eligibility read fails
		waitHandback(t, s, j)
		waitText := func() string {
			for i := 0; i < 100; i++ {
				if m := msgs(); len(m) > 0 {
					return strings.Join(m, "\n")
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("no release announcement arrived")
			return ""
		}()
		if !strings.Contains(waitText, "无法确认") || strings.Contains(waitText, "将于") ||
			strings.Contains(waitText, "不会自动重新领取") {
			t.Fatalf("the unknown release announcement stays uncertain without a promise: %q", waitText)
		}
		// The lookup recovers during the armed backoff: the fresh read
		// renders the automatic wait, never a replayed uncertainty.
		it, err := s.Item(ctx, pr.Name, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if it.WaitKind == "" || it.WaitNext == nil || !strings.Contains(it.Detail, "正在自动退避重试") ||
			strings.Contains(it.Detail, "无法确认") {
			t.Fatalf("a recovered lookup restores the automatic reading: %+v", it)
		}
		d := readDecisionOr(t, ctx, pr, j.Issue.ID)
		s.now = func() time.Time { return d.Wait.Next.Add(time.Minute) }
		if j2, err := s.Claim(ctx); err != nil || j2.Claim == "" {
			t.Fatalf("the due claim resumes after the unknown recovers: %+v %v", j2, err)
		}
	})
}

// An exhausted wait handed back through Finish pauses for a human, not an
// automatic wait: the pause's reason and human recovery instructions must
// survive the handoff unchanged, and the handoff must not spend the
// admission lookup the automatic wait would use — there is no schedule
// left to annotate.
func TestWaitExhaustionPauseKeepsHumanWording(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, failGet int) decision {
		t.Helper()
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		fixed := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
		s.now = func() time.Time { return fixed }
		var d decision
		for attempt := 1; attempt <= maxWaitCount+1; attempt++ {
			j, err := s.Claim(ctx)
			if err != nil || j.Claim == "" {
				t.Fatalf("attempt %d claim failed: %v %+v", attempt, err, j)
			}
			gets := f.gets.Load()
			if attempt == maxWaitCount+1 {
				f.issues[0].Labels = []string{"clickvibe:ignore"}
				f.failGet = failGet
			}
			if err := s.Finish(ctx, j.Claim, p.Result{Status: "wait", Summary: waitCause503}); err != nil {
				t.Fatalf("attempt %d finish failed: %v", attempt, err)
			}
			d = readDecisionOr(t, ctx, pr, j.Issue.ID)
			if attempt == maxWaitCount+1 && f.gets.Load() != gets {
				t.Fatalf("the exhausted pause must not spend an admission read: %d -> %d", gets, f.gets.Load())
			}
			if attempt <= maxWaitCount {
				fixed = d.Wait.Next
			}
		}
		return d
	}
	for _, tc := range []struct {
		name    string
		failGet int
	}{
		{"excluded", 0},
		{"lookup failed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := run(t, tc.failGet)
			if d.Hold != "paused" {
				t.Fatalf("the exhausted wait pauses for a human: %+v", d)
			}
			if !strings.Contains(d.Detail, "自动等待 7 次后仍未恢复，已暂停等待人工处理") ||
				!strings.Contains(d.Detail, "可通过恢复入口继续") {
				t.Fatalf("the pause keeps its reason and human recovery instructions: %q", d.Detail)
			}
			if strings.Contains(d.Detail, "排除标签") || strings.Contains(d.Detail, "领取资格暂时无法确认") {
				t.Fatalf("the pause must not be re-annotated as an admission verdict: %q", d.Detail)
			}
			if !strings.Contains(d.Detail, waitCause503) {
				t.Fatalf("the pause keeps the run's own cause: %q", d.Detail)
			}
		})
	}
}
