package mergequeue

import (
	"testing"
	"time"
)

// A remote ref read on a slow but healthy route answers in tens of seconds.
// One attempt therefore keeps a two-minute default, and the preflight read
// budget never cuts that first attempt short.
func TestRemoteReadDefaultsTolerateASlowRoute(t *testing.T) {
	if remoteRefAttemptTimeout != 2*time.Minute {
		t.Fatalf("remote ref attempt timeout = %s, want 2m", remoteRefAttemptTimeout)
	}
	if publishRefReadTimeout < remoteRefAttemptTimeout {
		t.Fatalf("publish ref read budget %s is shorter than one attempt (%s)",
			publishRefReadTimeout, remoteRefAttemptTimeout)
	}
}
