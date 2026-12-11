package intake

import (
	"testing"
	"time"
)

// A snapshot fetch on a slow but healthy route takes tens of seconds, so the
// fetch keeps a two-minute default budget before the caller's own timeout.
func TestSnapshotFetchBudgetToleratesASlowRoute(t *testing.T) {
	if gitFetchTimeout != 2*time.Minute {
		t.Fatalf("git fetch timeout = %s, want 2m", gitFetchTimeout)
	}
}
