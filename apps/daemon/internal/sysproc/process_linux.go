//go:build linux

package sysproc

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// bootID is constant for the lifetime of the kernel; cache the read,
// including the error so a failing boot id never flaps to "no id".
var bootID = sync.OnceValues(func() (string, error) {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("sysproc: read kernel boot id: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
})

// inspectProcess reads /proc/<pid>/stat: after the comm field (inside
// the last ')'), fields[0] is state (field 3) and fields[19] is
// starttime (field 22). Combined with the boot ID this is stable across
// pid reuse. The marker format is unchanged from previous releases so
// recorded markers keep matching.
func inspectProcess(pid int) (procState, error) {
	return inspectProcessWithReadFile(pid, os.ReadFile)
}

// inspectProcessWithReadFile is inspectProcess with an injectable read
// function for deterministic tests. Besides ENOENT on open, a procfs
// stat read can also fail with ESRCH when the process exits between
// open and read; both mean the process is absent.
func inspectProcessWithReadFile(pid int, readFile func(string) ([]byte, error)) (procState, error) {
	statRaw, err := readFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH) {
			return procState{}, ErrProcessAbsent
		}
		return procState{}, fmt.Errorf("sysproc: read /proc/%d/stat: %w", pid, err)
	}
	s := string(statRaw)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return procState{}, fmt.Errorf("sysproc: malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 20 {
		return procState{}, fmt.Errorf("sysproc: short /proc/%d/stat", pid)
	}
	id, err := bootID()
	if err != nil {
		return procState{}, err
	}
	start := fields[19]
	// A task sampled between death and its reaping release carries its
	// exact recorded identity in one of two terminal states: 'Z'
	// (EXIT_ZOMBIE) or 'X' (EXIT_DEAD). Both are terminated and must
	// classify as zombie so neither can ever count as a live, recoverable
	// run; the 'X' window is observable when the parent-context release
	// lags the exit under load.
	return procState{
		zombie: fields[0] == "Z" || fields[0] == "X",
		marker: "linux/" + id + "/" + start,
	}, nil
}

// legacyMarkerMatch reports whether a stored pre-M1 marker matches the
// observed process. Linux markers never changed format, so the exact
// comparison in ProcessMatches is sufficient.
func legacyMarkerMatch(_ time.Time, _ string) bool {
	return false
}
