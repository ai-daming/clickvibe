package github

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A fetch that succeeds but cannot resolve the target ref reports the
// resolve failure itself and never hands back a stale SHA.
func TestBaseResolveFailureIsDistinctAndReturnsNoStaleSHA(t *testing.T) {
	fakeBin(t, []fakeRule{
		{"fetch origin +refs/heads/main:refs/remotes/origin/main*", "0", "", ""},
		{"rev-parse refs/remotes/origin/main*", "1", "", "fatal: ambiguous argument 'refs/remotes/origin/main': unknown revision\\n"},
	}...)
	h := testHost(t)
	sha, err := h.Base(context.Background())
	if err == nil || sha != "" {
		t.Fatalf("resolve failure = %q, %v; want no stale SHA and an error", sha, err)
	}
	if !strings.Contains(err.Error(), "resolve base") {
		t.Fatalf("resolve failure lost its phase: %v", err)
	}
	if protocol.IsTransient(err) {
		t.Fatalf("an unknown local ref is not a transient remote outage: %v", err)
	}
	if !hasCall(t, "fetch origin +refs/heads/main:refs/remotes/origin/main") || !hasCall(t, "rev-parse refs/remotes/origin/main") {
		t.Fatalf("expected both fetch and resolve calls: %s", strings.Join(logLines(t), "\n"))
	}
}
