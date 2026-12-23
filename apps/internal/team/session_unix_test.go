//go:build !windows

package team

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

// probeTestGroup probes whether the process group pgid is still alive:
// nil means alive, os.ErrProcessDone means the whole group is gone. Any
// other probing failure fails the test instead of being read as death.
func probeTestGroup(t *testing.T, pgid int) error {
	t.Helper()
	killErr := syscall.Kill(-pgid, 0)
	if errors.Is(killErr, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	if killErr != nil {
		t.Fatalf("probe process group %d: %v", pgid, killErr)
	}
	return nil
}
