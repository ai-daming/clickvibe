//go:build darwin

package sysproc

import (
	"testing"

	"golang.org/x/sys/unix"
)

// assertNewSession verifies the child became the leader of a new
// session (Setsid) via Getsid.
func assertNewSession(t *testing.T, pid int) {
	t.Helper()
	sid, err := unix.Getsid(pid)
	if err != nil {
		t.Fatalf("Getsid(%d): %v", pid, err)
	}
	if sid != pid {
		t.Fatalf("detached child sid = %d, want own pid %d", sid, pid)
	}
}
