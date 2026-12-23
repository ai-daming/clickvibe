package team

import (
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

// testSleeperEnv marks a test binary invocation as the stand-in session
// process spawned by the session tests.
const testSleeperEnv = "CV_TEST_SESSION_SLEEPER"

// TestSessionSleeper is spawned by the session tests as a stand-in model
// session: with the marker env var set it sleeps far beyond any watchdog
// window; run directly by the suite it returns immediately.
func TestSessionSleeper(t *testing.T) {
	if os.Getenv(testSleeperEnv) != "1" {
		return
	}
	time.Sleep(30 * time.Second)
}

// startTestSleeper spawns the TestSessionSleeper helper as a stand-in
// session process that stays alive for the whole test window.
func startTestSleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestSessionSleeper$")
	cmd.Env = append(os.Environ(), testSleeperEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd
}

// testGroupGone reports whether a probeTestGroup result says the group is
// really gone.
func testGroupGone(err error) bool {
	return errors.Is(err, os.ErrProcessDone)
}
