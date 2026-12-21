package server

import (
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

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
	if waitSpent(&d, wantNext) {
		t.Fatal("waitSpent must be false when explicit wait becomes due at Next")
	}
	if !waitSpent(&d, fixed.Add(maxExplicitWaitWindow+2*time.Minute)) {
		t.Fatal("waitSpent must be true past maxExplicitWaitWindow + 1m")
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
	if !waitSpent(&d, fixed.Add(maxWaitWindow+time.Second)) {
		t.Fatal("fallback wait must respect normal 1h waitSpent bound")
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
