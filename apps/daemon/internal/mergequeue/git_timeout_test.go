package mergequeue

import (
	"testing"
	"time"
)

// A remote ref read on a slow but healthy route answers in tens of seconds.
// One attempt therefore keeps a two-minute default. What matters beyond that
// number is how the budgets relate: every read budget must fit the whole
// three-attempt ladder, backoffs and pipe waits included (a budget equal to
// one attempt makes both deadlines coincide, so the timeout retry can never
// fire), and the publish phase must hold its pre-write read and still reserve
// the push a full attempt of its own.
func TestRemoteReadDefaultsTolerateASlowRoute(t *testing.T) {
	if remoteRefAttemptTimeout != 2*time.Minute {
		t.Fatalf("remote ref attempt timeout = %s, want 2m", remoteRefAttemptTimeout)
	}
	// The ladder spends its three attempts, the two default backoffs and the
	// pipe wait after each canceled attempt. A budget of bare three attempts
	// would cut the third one short.
	const overhead = 500*time.Millisecond + 1500*time.Millisecond + 3*2*time.Second
	ladder := 3*remoteRefAttemptTimeout + overhead
	for name, budget := range map[string]time.Duration{
		"publish preflight read": publishRefReadTimeout,
		"inspection probe":       inspectProbeTimeout,
	} {
		if budget < ladder {
			t.Fatalf("%s budget %s cannot fit the whole read ladder (%s)",
				name, budget, ladder)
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
