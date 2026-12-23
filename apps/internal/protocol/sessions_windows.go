//go:build windows

package protocol

import (
	"fmt"
	"strconv"

	"golang.org/x/sys/windows"
)

// ProcessStart renders the one start marker both sides compare: the
// process creation time as raw FILETIME 100ns ticks in decimal, stable for
// a process's whole life on Windows. An error means the process is gone or
// unreadable; the caller then leaves the group alone.
func ProcessStart(pid int) (string, error) {
	if pid <= 0 || uint64(pid) > uint64(^uint32(0)) {
		return "", fmt.Errorf("process start: pid %d out of uint32 range", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", fmt.Errorf("process start: OpenProcess(pid %d): %w", pid, err)
	}
	defer windows.CloseHandle(h)
	return ProcessStartHandle(h)
}

// ProcessStartHandle reads the start marker from an already-open process
// handle: the creation time as raw FILETIME high/low combined into a uint64
// of 100ns ticks, in decimal. A missing creation time is an error — a
// marker that cannot be verified must not match anything.
func ProcessStartHandle(h windows.Handle) (string, error) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return "", fmt.Errorf("process start: GetProcessTimes: %w", err)
	}
	ticks := uint64(creation.HighDateTime)<<32 | uint64(creation.LowDateTime)
	if ticks == 0 {
		return "", fmt.Errorf("process start: GetProcessTimes reported no creation time")
	}
	return strconv.FormatUint(ticks, 10), nil
}
