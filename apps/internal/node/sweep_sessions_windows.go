//go:build windows

package node

import (
	"errors"
	"fmt"
	"math"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"golang.org/x/sys/windows"
)

// Only a vanished process is known to be inactive. Check liveness and
// creation time on one handle, so PID reuse cannot redirect either query.
func probeSession(pid int, start func(int) (string, error)) (string, bool, error) {
	if pid <= 1 || uint64(pid) > math.MaxUint32 {
		return "", true, fmt.Errorf("invalid session pid %d", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
		return "", false, nil
	}
	if err != nil {
		return "", true, err
	}
	defer windows.CloseHandle(h)
	state, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return "", true, err
	}
	switch state {
	case windows.WAIT_OBJECT_0:
		return "", false, nil
	case uint32(windows.WAIT_TIMEOUT):
		var marker string
		if start != nil {
			marker, err = start(pid)
		} else {
			marker, err = p.ProcessStartHandle(h)
		}
		return marker, true, err
	default:
		return "", true, fmt.Errorf("session wait returned %d", state)
	}
}

// The launcher owns its job and closes it on parent exit. A sessions
// record alone cannot prove ownership of a process still running here.
var killGroup = func(int) error {
	return errors.New("live process ownership cannot be verified, keeping the workspace")
}
