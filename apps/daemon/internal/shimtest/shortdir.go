package shimtest

import (
	"os"
	"testing"
)

// ShortSocketRoot returns a genuinely short, test-owned directory for
// hosting Unix sockets, independent of TMPDIR: agents run with managed task
// temp dirs long enough that binding a socket under them fails at the
// kernel's sun_path limit. Like the sysproc fallback it hosts the socket
// below /tmp; unlike that shared per-UID root the directory itself is
// test-owned and removed at cleanup.
func ShortSocketRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "cv-sock-")
	if err != nil {
		t.Fatalf("mkdir short socket root: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}
