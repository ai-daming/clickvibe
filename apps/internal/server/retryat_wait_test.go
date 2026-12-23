package server

import (
	"encoding/json"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestModelWaitDueInRunnerQueueKeepsItsRetry(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	var legacy decision
	if err := json.Unmarshal([]byte(`{"wait":{"kind":"model","reason":"HTTP 503","count":1,"first":"2026-12-21T23:17:06Z","next":"2026-12-21T23:17:36Z"}}`), &legacy); err != nil {
		t.Fatal(err)
	}
	const id = "opaque"
	if err := legacy.save(ctx, pr, id); err != nil {
		t.Fatal(err)
	}
	now := legacy.Wait.Next.Add(73 * time.Minute)
	s.now = func() time.Time { return now }
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" || j.Issue.ID != id {
		t.Fatalf("retry queued for more than an hour should be claimable: %+v %v", j, err)
	}
	if err := s.Finish(ctx, j.Claim, p.Result{Status: "wait", Summary: "HTTP 503"}); err != nil {
		t.Fatal(err)
	}
	d := readDecisionOr(t, ctx, pr, id)
	if d.Hold != "" || d.Wait == nil || d.Wait.Count != 2 || !d.Wait.First.Equal(legacy.Wait.First) || !d.Wait.Next.Equal(now.Add(time.Minute)) {
		t.Fatalf("the quick failure after the queue delay should schedule retry 2: hold=%q wait=%+v", d.Hold, d.Wait)
	}
}

func TestModelWaitResumedSessionRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		run     time.Duration
		restart bool
		want    int
	}{
		{name: "just below threshold", run: 10*time.Minute - time.Second, want: 2},
		{name: "at threshold", run: 10 * time.Minute, want: 1},
		{name: "long run across restart", run: 3*time.Hour + 47*time.Minute, restart: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, pr, root := setup(t, false)
			ctx := t.Context()
			now := time.Now()
			s.now = func() time.Time { return now }
			finishWait := func(j p.Job) {
				t.Helper()
				if err := s.Finish(ctx, j.Claim, p.Result{Status: "wait", Summary: "HTTP 503"}); err != nil {
					t.Fatal(err)
				}
			}
			claim := func() p.Job {
				t.Helper()
				j, err := s.Claim(ctx)
				if err != nil || j.Claim == "" {
					t.Fatalf("claim: %+v %v", j, err)
				}
				return j
			}
			first := claim()
			finishWait(first)
			old := readDecisionOr(t, ctx, pr, first.Issue.ID).Wait
			now = old.Next
			j := claim()
			finishAt := now.Add(tc.run)
			restartAt := now.Add(tc.run / 2)
			for now.Before(finishAt) {
				now = now.Add(min(ttl/2, finishAt.Sub(now)))
				if _, err := s.current(j.Claim, true); err != nil {
					t.Fatal(err)
				}
				if tc.restart && !now.Before(restartAt) {
					restarted, err := New(root, []p.Project{pr}, map[string]p.Host{pr.Name: f}, false)
					if err != nil {
						t.Fatal(err)
					}
					restarted.now = s.now
					s, restartAt = restarted, finishAt.Add(time.Second)
				}
			}
			finishWait(j)
			d := readDecisionOr(t, ctx, pr, j.Issue.ID)
			wantFirst := old.First
			if tc.want == 1 {
				wantFirst = finishAt
			}
			if d.Hold != "" || d.Wait == nil || d.Wait.Count != tc.want || !d.Wait.First.Equal(wantFirst) || !d.Wait.Next.Equal(finishAt.Add(waitBackoff(tc.want, "model"))) {
				t.Fatalf("session ran %s: hold=%q wait=%+v, want count=%d first=%v", tc.run, d.Hold, d.Wait, tc.want, wantFirst)
			}
		})
	}
}

func TestModelWaitExplicitRetryAtWithinWindow(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	fixed := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }

	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim failed: %v %+v", err, j)
	}
	retryAt := fixed.Add(2 * time.Hour)
	if err := s.Finish(ctx, j.Claim, p.Result{
		Status:  "wait",
		Summary: `{"code":"1308","message":"quota window"}`,
		RetryAt: retryAt,
	}); err != nil {
		t.Fatal(err)
	}

	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.Hold == "paused" {
		t.Fatalf("explicit 2h retryAt should not pause at 1h: %+v", d)
	}
	wantNext := retryAt.Add(retryAtBuffer)
	if d.Wait == nil || !d.Wait.Next.Equal(wantNext) || !d.Wait.ExplicitUntil.Equal(wantNext) {
		t.Fatalf("got wait %+v, want Next/ExplicitUntil=%v", d.Wait, wantNext)
	}
	if explicitWaitSpent(&d, wantNext) {
		t.Fatal("the explicit wait still has budget at Next")
	}
	if !explicitWaitSpent(&d, fixed.Add(maxExplicitWaitWindow+2*time.Minute)) {
		t.Fatal("the explicit wait is spent past maxExplicitWaitWindow + 1m")
	}

	// Still waiting before Next.
	s.now = func() time.Time { return wantNext.Add(-time.Second) }
	if job, err := s.Claim(ctx); err != nil || job.Claim != "" {
		t.Fatalf("expected no claim before Next, got %+v err=%v", job, err)
	}
	// Due at Next: re-claimable.
	s.now = func() time.Time { return wantNext }
	if job, err := s.Claim(ctx); err != nil || job.Claim == "" {
		t.Fatalf("expected claimable at Next, got %+v err=%v", job, err)
	}
}

func TestModelWaitExplicitRetryAtBeyondMaxFallsBack(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	fixed := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }

	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatalf("claim failed: %v %+v", err, j)
	}
	// 7 hours exceeds maxExplicitWaitWindow (6h): falls back to normal backoff.
	if err := s.Finish(ctx, j.Claim, p.Result{
		Status:  "wait",
		Summary: "quota window far away",
		RetryAt: fixed.Add(7 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Wait.ExplicitUntil.IsZero() {
		t.Fatalf("expected ExplicitUntil to be cleared on fallback, got %+v", d.Wait)
	}
	if want := fixed.Add(waitBackoff(1, "model")); !d.Wait.Next.Equal(want) {
		t.Fatalf("got Next=%v, want normal backoff %v", d.Wait.Next, want)
	}
	fixed = d.Wait.Next.Add(maxExplicitWaitWindow)
	if job, err := s.Claim(ctx); err != nil || job.Claim == "" {
		t.Fatalf("fallback backoff should still be claimable: %+v %v", job, err)
	}
}

func TestModelWaitZeroRetryAtPreservesNormalBounds(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	fixed := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixed }

	for attempt := 1; attempt <= maxWaitCount+1; attempt++ {
		j, err := s.Claim(ctx)
		if err != nil || j.Claim == "" {
			t.Fatalf("attempt %d claim failed: %v %+v", attempt, err, j)
		}
		if err := s.Finish(ctx, j.Claim, p.Result{
			Status:  "wait",
			Summary: "HTTP 429: rate limit",
		}); err != nil {
			t.Fatalf("attempt %d finish failed: %v", attempt, err)
		}
		d, err := readDecision(ctx, pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		if d.Wait == nil || d.Wait.Count != attempt {
			t.Fatalf("attempt %d should accumulate on the same wait: %+v", attempt, d.Wait)
		}
		if attempt <= maxWaitCount {
			if d.Hold == "paused" {
				t.Fatalf("attempt %d should not pause yet", attempt)
			}
			if !d.Wait.ExplicitUntil.IsZero() {
				t.Fatalf("attempt %d should have zero ExplicitUntil", attempt)
			}
			fixed = d.Wait.Next
		} else if d.Hold != "paused" {
			t.Fatalf("attempt %d should pause after maxWaitCount, got hold=%q", attempt, d.Hold)
		}
	}
}
