package team

import (
	"flag"
	"os"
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
func TestMain(m *testing.M) {
	os.Unsetenv("CLICKVIBE_STEER")
	if f := flag.Lookup("test.parallel"); f != nil {
		if n, err := strconv.Atoi(f.Value.String()); err == nil && n < testParallelFloor {
			_ = flag.Set("test.parallel", strconv.Itoa(testParallelFloor))
		}
	}
	code := m.Run()
	cleanupRepoTemplate()
	os.Exit(code)
}
