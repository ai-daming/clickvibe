package mergequeue

import (
	"testing"
	"time"
)

// A remote ref read on a slow but healthy route answers in tens of seconds.
// One attempt therefore keeps a two-minute default. Every read budget leaves
// room for a full first attempt and one retry after it: a budget equal to one
// attempt makes both deadlines coincide, so the timeout retry can never fire
// and the failure loses its attempt-level cause.
func TestRemoteReadDefaultsTolerateASlowRoute(t *testing.T) {
	if remoteRefAttemptTimeout != 2*time.Minute {
		t.Fatalf("remote ref attempt timeout = %s, want 2m", remoteRefAttemptTimeout)
	}
	for name, budget := range map[string]time.Duration{
		"publish preflight read": publishRefReadTimeout,
		"inspection probe":       inspectProbeTimeout,
	} {
		if budget < 2*remoteRefAttemptTimeout {
			t.Fatalf("%s budget %s leaves no retry after one attempt (%s)",
				name, budget, remoteRefAttemptTimeout)
		}
	}
}
