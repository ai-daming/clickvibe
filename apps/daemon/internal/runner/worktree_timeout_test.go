package runner

import (
	"testing"
	"time"
)

// Git remote operations on a slow but healthy route take tens of seconds per
// request. One command therefore keeps a two-minute default, and the base
// fetch budget still fits three full attempts plus the default read backoff
// and the pipe wait after each canceled attempt.
func TestRemoteGitDefaultsTolerateASlowRoute(t *testing.T) {
	if gitCommandTimeout != 2*time.Minute {
		t.Fatalf("git command timeout = %s, want 2m", gitCommandTimeout)
	}
	if want := 3*gitCommandTimeout + 10*time.Second; baseFetchBudget != want {
		t.Fatalf("base fetch budget = %s, want %s", baseFetchBudget, want)
	}
}
