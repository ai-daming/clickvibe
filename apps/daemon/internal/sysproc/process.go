//go:build linux || darwin

package sysproc

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ProcessMarker returns the stable identity string of a running
// process: on Linux the kernel boot id plus /proc start time, on Darwin
// the sysctl KERN_PROC_PID startup time with subsecond precision. A
// reaped-but-unwaited (zombie) pid is rejected: it must never be
// treated as a recoverable run. Definite absence wraps ErrProcessAbsent;
// inspection failures surface as errors so callers fail closed.
func ProcessMarker(ctx context.Context, pid int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if pid <= 0 {
		return "", fmt.Errorf("sysproc: invalid pid %d", pid)
	}
	state, err := inspectProcess(pid)
	if errors.Is(err, ErrProcessAbsent) {
		return "", fmt.Errorf("sysproc: pid %d: %w", pid, ErrProcessAbsent)
	}
	if err != nil {
		return "", fmt.Errorf("sysproc: inspect pid %d: %w", pid, err)
	}
	if state.zombie {
		return "", fmt.Errorf("sysproc: pid %d is a zombie: %w", pid, ErrProcessAbsent)
	}
	return state.marker, nil
}

// ProcessMatches reports whether pid is currently alive, not a zombie,
// and its recorded identity matches marker. Definite outcomes
// (absence, zombie, identity mismatch) return (false, nil); only a real
// inspection failure returns an error, so callers can fail closed
// instead of signalling a possibly reused pid.
//
// On Darwin, markers recorded by earlier releases ("darwin/" plus the
// `ps -o lstart=` timestamp, second resolution) keep matching live
// processes so recovery and cleanup of pre-upgrade actors stays intact;
// such legacy matches are exact to one second only.
func ProcessMatches(ctx context.Context, pid int, marker string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if marker == "" || pid <= 0 {
		return false, nil
	}
	state, err := inspectProcess(pid)
	if errors.Is(err, ErrProcessAbsent) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("sysproc: inspect pid %d: %w", pid, err)
	}
	if state.zombie {
		return false, nil
	}
	if state.marker == marker {
		return true, nil
	}
	return legacyMarkerMatch(state.start, marker), nil
}

// procState is the platform-inspected view of a pid.
type procState struct {
	zombie bool
	marker string
	start  time.Time
}
