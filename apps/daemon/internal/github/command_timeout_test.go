package github

import (
	"testing"
	"time"
)

// A gh call on a slow but healthy route takes tens of seconds. The command's
// own budget therefore keeps a two-minute default instead of cutting off a
// request, above all a write, that was about to complete.
func TestCommandBudgetToleratesASlowRoute(t *testing.T) {
	if commandTimeout != 2*time.Minute {
		t.Fatalf("GitHub CLI command timeout = %s, want 2m", commandTimeout)
	}
}
