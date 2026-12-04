//go:build linux || darwin

package runner

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// ProcessMarker returns a stable identity string for a running process:
// on Linux the kernel boot ID plus /proc start time, on Darwin the
// sysctl KERN_PROC_PID startup time with subsecond precision (legacy
// pre-upgrade "darwin/<lstart>" markers still match through
// ProcessAlive). Zombies are rejected: a reaped-but-unwaited pid must
// never be treated as a recoverable run.
func ProcessMarker(ctx context.Context, pid int) (string, error) {
	return sysproc.ProcessMarker(ctx, pid)
}

// ProcessAlive reports whether pid is currently alive, not a zombie, and its
// identity matches marker. Use it during startup recovery before reattaching
// to (or killing) a recorded subprocess. Definite absence, zombie state, or
// identity mismatch yields false; only inspection failures would surface,
// and they also yield false here to keep the historical fail-safe contract
// for callers that treat "not alive" as "safe to ignore".
func ProcessAlive(ctx context.Context, pid int, marker string) bool {
	ok, err := sysproc.ProcessMatches(ctx, pid, marker)
	return err == nil && ok
}
