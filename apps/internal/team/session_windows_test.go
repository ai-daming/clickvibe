//go:build windows

package team

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// probeTestGroup probes whether the session's launcher process (the group
// leader recorded as pgid) is still alive: nil means alive, os.ErrProcessDone
// means it has exited. Only ERROR_INVALID_PARAMETER or WAIT_OBJECT_0 count
// as death; any other failure fails the test instead of being read as death.
func probeTestGroup(t *testing.T, pgid int) error {
	t.Helper()
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pgid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return os.ErrProcessDone
		}
		t.Fatalf("OpenProcess(%d): %v", pgid, err)
	}
	defer windows.CloseHandle(h)
	event, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		t.Fatalf("WaitForSingleObject(%d): %v", pgid, err)
	}
	switch event {
	case windows.WAIT_OBJECT_0:
		return os.ErrProcessDone
	case uint32(windows.WAIT_TIMEOUT):
		return nil
	default:
		t.Fatalf("WaitForSingleObject(%d): unexpected event %d", pgid, event)
	}
	return nil
}
