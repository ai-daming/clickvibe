package api

import (
	"net/netip"
	"sync"
	"testing"
	"time"
)

func TestLoginIP(t *testing.T) {
	for _, test := range []struct {
		addr string
		want string
	}{
		{"192.0.2.1:4000", "192.0.2.1"},
		{"[::ffff:192.0.2.1]:5000", "192.0.2.1"},
		{"[2001:0DB8::1]:80", "2001:db8::1"},
		{"[fe80::1%test]:80", "fe80::1"},
		{"192.0.2.1", "192.0.2.1"},
		{"malformed-input", "invalid IP"},
	} {
		if got := loginIP(test.addr).String(); got != test.want {
			t.Errorf("loginIP(%q) = %q, want %q", test.addr, got, test.want)
		}
	}
}

func TestLoginLimiterCooldownAndReset(t *testing.T) {
	var limiter loginLimiter
	now := time.Unix(100, 0)
	ip := netip.MustParseAddr("192.0.2.1")

	finish := func(result loginResult) {
		t.Helper()
		attempt, retry := limiter.begin(ip, now)
		if attempt == nil || retry != 0 {
			t.Fatalf("attempt unexpectedly blocked for %s", retry)
		}
		attempt.finish(now, result)
	}
	for range loginFailureLimit - 1 {
		finish(loginFailed)
	}
	finish(loginNeutral)
	finish(loginSucceeded)
	for range loginFailureLimit {
		finish(loginFailed)
	}

	now = now.Add(17 * time.Second)
	if attempt, retry := limiter.begin(ip, now); attempt != nil || retry != 43*time.Second {
		t.Fatalf("cooldown decision = %v, %s", attempt != nil, retry)
	}
	now = now.Add(43 * time.Second)
	finish(loginFailed)
	finish(loginSucceeded)
}

func TestLoginLimiterConcurrentReservations(t *testing.T) {
	var limiter loginLimiter
	now := time.Unix(100, 0)
	ip := netip.MustParseAddr("192.0.2.1")
	var workers sync.WaitGroup
	attempts := make(chan *loginAttempt, loginFailureLimit*3)
	for range cap(attempts) {
		workers.Go(func() {
			attempt, retry := limiter.begin(ip, now)
			if attempt != nil {
				attempts <- attempt
			} else if retry != time.Second {
				t.Errorf("reservation wait = %s, want 1s", retry)
			}
		})
	}
	workers.Wait()
	close(attempts)
	if len(attempts) != loginFailureLimit {
		t.Fatalf("reservations = %d, want %d", len(attempts), loginFailureLimit)
	}
	for attempt := range attempts {
		workers.Go(func() { attempt.finish(now, loginFailed) })
	}
	workers.Wait()
	if attempt, retry := limiter.begin(ip, now); attempt != nil || retry != loginCooldown {
		t.Fatalf("cooldown decision = %v, %s", attempt != nil, retry)
	}
}

func TestLoginLimiterBoundsAndPrunesState(t *testing.T) {
	var limiter loginLimiter
	now := time.Unix(100, 0)
	cooling := netip.MustParseAddr("192.0.2.1")
	for range loginFailureLimit {
		attempt, _ := limiter.begin(cooling, now)
		attempt.finish(now, loginFailed)
	}
	ip := netip.MustParseAddr("2001:db8::1")
	for range loginLimiterSize + 32 {
		attempt, retry := limiter.begin(ip, now)
		if attempt == nil || retry != 0 {
			t.Fatalf("fresh entry blocked for %s", retry)
		}
		attempt.finish(now, loginNeutral)
		ip = ip.Next()
	}
	if len(limiter.entries) != loginLimiterSize {
		t.Fatalf("entries = %d, want %d", len(limiter.entries), loginLimiterSize)
	}
	if attempt, retry := limiter.begin(cooling, now); attempt != nil || retry != loginCooldown {
		t.Fatalf("live cooldown evicted: %v, %s", attempt != nil, retry)
	}

	_, _ = limiter.begin(ip, now.Add(loginIdleTTL))
	if len(limiter.entries) != 1 {
		t.Fatalf("entries after pruning = %d, want 1", len(limiter.entries))
	}
}
