package team

import (
	"os"
	"testing"
)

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
	os.Exit(m.Run())
}
