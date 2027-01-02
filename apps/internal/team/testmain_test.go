package team

import (
	"flag"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
)

// testParallelFloor keeps the package's wait-heavy parallel tests overlapping
// on small hosts. testing's default -parallel equals GOMAXPROCS, so on a
// 2-vCPU CI runner the 300+ t.Parallel tests that mostly wait on subprocesses
// and real-clock timers would run only two at a time while the machine idles.
// An explicit -test.parallel is parsed after TestMain and still wins.
const testParallelFloor = 8

// TestMain isolates the Team test process from ambient harness switches:
// CLICKVIBE_STEER is an external steering toggle whose ambient value (e.g.
// `CLICKVIBE_STEER=1` inside a managed worker) is an exact secret by variable
// name alone in redactSecrets. Left in place it would blank matching digits
// inside diagnostics under test (e.g. `exit status 1` becoming
// `exit status [redacted]`), hiding the classification and redaction evidence
// the regressions assert on. Production redaction is untouched: tests that
// exercise ambient-variable behaviour set their own values with t.Setenv.
//
// A missing GOCACHE is pinned to one process-private directory. The shared
// fake-model fixtures root their scripts in the cache the Team resolves, so
// a fixture team and the run team must resolve the same cache root: with an
// explicit GOCACHE both take the inherited-cache path in buildCache and
// share one writable root. Left unset, each team falls back to its own
// dir/gocache and the fixture bin lands outside the run sandbox's writable
// set — on Linux the bubblewrap root is read-only there and the first fake
// model launch dies on its counter write. Tests that need the unset
// semantics still clear it themselves with t.Setenv("GOCACHE", "").
func TestMain(m *testing.M) {
	os.Unsetenv("CLICKVIBE_STEER")
	pinned := ""
	if os.Getenv("GOCACHE") == "" {
		dir, err := os.MkdirTemp("", "cv-team-gocache-")
		if err != nil {
			fmt.Fprintf(os.Stderr, "testmain: pin GOCACHE: %v\n", err)
			os.Exit(2)
		}
		pinned = dir
		os.Setenv("GOCACHE", dir)
	}
	if f := flag.Lookup("test.parallel"); f != nil {
		if n, err := strconv.Atoi(f.Value.String()); err == nil && n < testParallelFloor {
			_ = flag.Set("test.parallel", strconv.Itoa(testParallelFloor))
		}
	}
	code := m.Run()
	cleanupRepoTemplate()
	if pinned != "" {
		os.RemoveAll(pinned)
	}
	os.Exit(code)
}

// sandboxBoundaryTempDir places denial probes outside Linux's writable
// private /tmp, where bubblewrap can create writable mountpoint ancestors.
func sandboxBoundaryTempDir(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "linux" {
		dir, err := os.MkdirTemp("/var/tmp", "cv-boundary-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.RemoveAll(dir); err != nil {
				t.Error(err)
			}
		})
		return dir
	}
	return t.TempDir()
}
