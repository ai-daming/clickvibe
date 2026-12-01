//go:build linux || darwin

package runner

import (
	"context"
	"fmt"
)

// procIdentity is the OS-specific view of a live process.
type procIdentity struct {
	alive  bool
	zombie bool
	marker string
}

// ProcessMarker returns a stable identity string for a running process:
// on Linux the kernel boot ID plus /proc start time, on Darwin the ps lstart
// timestamp. Zombies are rejected: a reaped-but-unwaited pid must never be
// treated as a recoverable run.
func ProcessMarker(ctx context.Context, pid int) (string, error) {
	id, err := processIdentity(ctx, pid)
	if err != nil {
		return "", err
	}
	if id.zombie {
		return "", fmt.Errorf("runner: pid %d is a zombie", pid)
	}
	return id.marker, nil
}

// ProcessAlive reports whether pid is currently alive, not a zombie, and its
// identity matches marker. Use it during startup recovery before reattaching
// to (or killing) a recorded subprocess.
func ProcessAlive(ctx context.Context, pid int, marker string) bool {
	if marker == "" || pid <= 0 {
		return false
	}
	id, err := processIdentity(ctx, pid)
	if err != nil || !id.alive || id.zombie {
		return false
	}
	return id.marker == marker
}
