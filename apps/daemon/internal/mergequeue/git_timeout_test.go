package mergequeue

import (
	"testing"
	"time"
)

// A remote ref read on a slow but healthy route answers in tens of seconds.
// One attempt therefore keeps a two-minute default. What matters beyond that
// number is how the budgets relate: every read budget must fit the whole
// three-attempt ladder (a budget equal to one attempt makes both deadlines
// coincide, so the timeout retry can never fire), and the publish phase must
// hold its pre-write read and still leave the push a budget of its own.
func TestRemoteReadDefaultsTolerateASlowRoute(t *testing.T) {
	if remoteRefAttemptTimeout != 2*time.Minute {
		t.Fatalf("remote ref attempt timeout = %s, want 2m", remoteRefAttemptTimeout)
	}
	for name, budget := range map[string]time.Duration{
		"publish preflight read": publishRefReadTimeout,
		"inspection probe":       inspectProbeTimeout,
	} {
		if budget < 3*remoteRefAttemptTimeout {
			t.Fatalf("%s budget %s cannot fit three attempts of %s",
				name, budget, remoteRefAttemptTimeout)
		}
	}
	if publishWriteTimeout < remoteRefAttemptTimeout {
		t.Fatalf("publish write budget %s is shorter than one attempt (%s)",
			publishWriteTimeout, remoteRefAttemptTimeout)
	}
	if publishTimeout < publishRefReadTimeout+publishWriteTimeout {
		t.Fatalf("publish phase budget %s cannot hold a full pre-write read (%s) and a full push (%s)",
			publishTimeout, publishRefReadTimeout, publishWriteTimeout)
	}
}
